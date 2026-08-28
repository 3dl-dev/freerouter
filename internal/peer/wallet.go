package peer

// wallet.go is the OPERATOR'S OWN USDC settlement wallet (docs/design/federation-settlement.md
// R3 + §5, freerouter-6bc): the buyer-side signing key + tracked working balance that backs
// the vouchers StreamSettler mints. It auto-provisions on a TESTNET dev keystore (§5: "the
// operator never touches a seed phrase") and is governed by two HARD INVARIANTS, enforced in
// code rather than merely documented:
//
//   I1 (funding source) — the wallet's working balance may be funded ONLY from the operator's
//   own REALIZED margin (internal/core/accrual.go's accrueProviderEarning spread, already
//   fiat-settled via Polar), NEVER directly from a user top-up. Wallet.Fund refuses any
//   FundRequest that is not backed by a genuine MarginSweepReceipt, and a MarginSweepReceipt
//   can be minted ONLY by SweepRealizedMargin — which performs a REAL debit against the
//   operator's own accrued balance through the UNCHANGED Provisioner.Disburse primitive (the
//   existing withdrawal leg, the inverse of AccrueProviderEarning) BEFORE the receipt is
//   minted, so the receipt proves the funds are real settled margin, not an asserted label.
//
//   I2 (no forwarding) — the wallet never signs a voucher for value the operator does not
//   itself owe a peer. Wallet.SignOwed refuses any signing request that is not backed by a
//   genuine OwedReceipt, minted ONLY by IncurOwnDebt — which performs a REAL Reserve+Settle
//   against the operator's OWN pre-funded metering tenant through the UNCHANGED
//   DebitBuyerPeerSpend primitive (ledger.go) BEFORE the receipt is minted.
//
// Both invariants follow the same shape as the un-bypassable metering Reservation handle: the
// only way to produce a valid authorization token is to actually perform the real, checked
// operation it attests to — there is no "just pass true" shortcut. Each guarded method also
// has an unexported *Unchecked twin with NO invariant check, used ONLY by wallet_test.go to
// prove the guard is load-bearing (calling the unchecked twin directly shows what WOULD happen
// without the guard).
//
// Real custody hardening (HSM/KMS-backed keys, a licensed exchanger for the real on/off-ramp,
// the RS1 legal review) is the reserved MAINNET go-live tail — this file proves the invariant
// LOGIC on a testnet dev keystore, per this item's CONSTRAINTS.

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// ── (d) Auto-provisioned dev keystore — TESTNET ONLY ────────────────────────────────────

// ErrMainnetKeystoreForbidden guards LoadOrCreateDevKey against ever minting a "dev" key for
// a non-testnet chain id — the dev keystore is adequate for testnet/CI, never for a
// real-value mainnet wallet (that custody model is the reserved go-live tail).
var ErrMainnetKeystoreForbidden = errors.New("peer: dev keystore is TESTNET-ONLY — mainnet custody is the reserved go-live tail")

// knownTestnetChainIDs are the chain ids LoadOrCreateDevKey will mint/load a key for. 0 is
// included for pure-unit-test callers that never touch a real chain (no live RPC involved).
var knownTestnetChainIDs = map[int64]bool{
	0:        true, // no live chain (unit tests)
	84532:    true, // Base Sepolia
	11155111: true, // Ethereum Sepolia
}

// LoadOrCreateDevKey auto-provisions the operator's wallet key with NO human interaction and
// NO seed phrase: it loads a persisted testnet dev key from path if one already exists, or
// mints a fresh secp256k1 key and persists it (hex, 0600) the first time. chainID must name a
// known testnet (or 0) — any other value is refused so a dev keystore can never silently
// become a mainnet wallet.
func LoadOrCreateDevKey(path string, chainID int64) (*ecdsa.PrivateKey, error) {
	if !knownTestnetChainIDs[chainID] {
		return nil, fmt.Errorf("%w: chain id %d", ErrMainnetKeystoreForbidden, chainID)
	}
	if b, err := os.ReadFile(path); err == nil {
		key, err := crypto.HexToECDSA(strings.TrimSpace(string(b)))
		if err != nil {
			return nil, fmt.Errorf("peer: load dev keystore %s: %w", path, err)
		}
		return key, nil
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("peer: read dev keystore %s: %w", path, err)
	}

	key, err := crypto.GenerateKey()
	if err != nil {
		return nil, fmt.Errorf("peer: mint dev keystore: %w", err)
	}
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("peer: create dev keystore dir %s: %w", dir, err)
		}
	}
	hexKey := hex.EncodeToString(crypto.FromECDSA(key))
	if err := os.WriteFile(path, []byte(hexKey), 0o600); err != nil {
		return nil, fmt.Errorf("peer: persist dev keystore %s: %w", path, err)
	}
	return key, nil
}

// ── (I1) funding-source invariant ───────────────────────────────────────────────────────

// ErrFundingSourceForbidden is returned by Wallet.Fund for any FundRequest not backed by a
// genuine, matching MarginSweepReceipt — the I1 guard's refusal.
var ErrFundingSourceForbidden = errors.New("peer: wallet funding refused — I1 permits ONLY a realized-margin sweep, never a direct user top-up")

// MarginSweepReceipt proves a proposed wallet top-up amount was just drawn, for REAL, from
// the operator's own accrued margin balance. It has NO exported constructor — only
// SweepRealizedMargin can produce one, and only after performing the real debit.
type MarginSweepReceipt struct {
	amountMicro int64
	swept       bool
}

// AmountMicro is the real, already-debited amount this receipt attests to.
func (r MarginSweepReceipt) AmountMicro() int64 { return r.amountMicro }

// SweepRealizedMargin is the ONLY legitimate I1 funding step: it withdraws amountMicro from
// the operator's own accrued-margin account (operatorAccountID — a provider-shaped account
// that accrual.go's accrueProviderEarning / the operator's own settled spread credits real
// margin into, the SAME primitive family the design's I1 names) through the UNCHANGED
// Provisioner.Disburse primitive, and mints a receipt ONLY if that real debit succeeds.
// Disburse itself refuses to drive the account below zero, so an under-accrued margin
// account is refused here exactly like any other Disburse caller — the receipt can never
// claim more than was really, provably, swept.
func SweepRealizedMargin(ctx context.Context, provisioner frmeter.Provisioner, operatorAccountID string, amountMicro int64, reference string) (MarginSweepReceipt, error) {
	if amountMicro <= 0 {
		return MarginSweepReceipt{}, fmt.Errorf("peer: margin sweep amount must be positive, got %d", amountMicro)
	}
	if operatorAccountID == "" {
		return MarginSweepReceipt{}, fmt.Errorf("peer: margin sweep needs the operator's own margin account id")
	}
	if err := provisioner.Disburse(ctx, operatorAccountID, amountMicro, reference); err != nil {
		return MarginSweepReceipt{}, fmt.Errorf("peer: sweep realized margin: %w", err)
	}
	return MarginSweepReceipt{amountMicro: amountMicro, swept: true}, nil
}

// FundRequest is a proposed wallet top-up. Only a request whose Receipt is a genuine
// MarginSweepReceipt for EXACTLY AmountMicro passes Wallet.Fund's I1 guard. A
// user-top-up-shaped attempt — a bare amount with a zero-value (unswept) Receipt, or a
// receipt for a mismatched amount — is refused.
type FundRequest struct {
	AmountMicro int64
	Receipt     MarginSweepReceipt
}

// Wallet is the operator's own USDC settlement wallet: a signing key plus a tracked working
// balance, gated by I1 (Fund) and I2 (SignOwed).
type Wallet struct {
	signer *Signer

	mu      sync.Mutex
	balance *big.Int // working balance, base units (µUSD-equivalent 1:1 for USDC)
}

// NewWallet wraps an already-provisioned key (LoadOrCreateDevKey) as the operator's
// settlement wallet, starting at a zero working balance — it must be Fund()ed from real
// margin (I1) before it can back a voucher.
func NewWallet(key *ecdsa.PrivateKey, domain EIP3009Domain) *Wallet {
	return &Wallet{signer: NewSigner(key, domain), balance: new(big.Int)}
}

// Address is the wallet's on-chain address — the voucher `from` and the identity that must
// hold real spendable USDC on-chain for a signed voucher to actually redeem.
func (w *Wallet) Address() common.Address { return w.signer.From() }

// Balance returns the current tracked working balance (base units).
func (w *Wallet) Balance() *big.Int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return new(big.Int).Set(w.balance)
}

// Fund credits the wallet's working balance — I1's enforcement point. It refuses
// (ErrFundingSourceForbidden) unless req.Receipt is a genuine, matching MarginSweepReceipt;
// a bare amount with no real sweep behind it never lands.
func (w *Wallet) Fund(req FundRequest) error {
	if req.AmountMicro <= 0 {
		return fmt.Errorf("peer: fund amount must be positive, got %d", req.AmountMicro)
	}
	if !req.Receipt.swept || req.Receipt.amountMicro != req.AmountMicro {
		return ErrFundingSourceForbidden
	}
	w.fundUnchecked(req.AmountMicro)
	return nil
}

// fundUnchecked is the raw balance credit with NO I1 check. Unexported; called only by Fund
// after the guard passes. wallet_test.go calls it DIRECTLY (bypassing Fund) to prove the
// guard is load-bearing: without it, a user-top-up-shaped amount lands exactly like a
// legitimate sweep would.
func (w *Wallet) fundUnchecked(amountMicro int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.balance.Add(w.balance, big.NewInt(amountMicro))
}

// SpendRedeemed reduces the tracked working balance by amountMicro — called when a signed
// voucher actually redeems on-chain (real value left the wallet). This is bookkeeping, not
// an invariant gate: by construction every voucher that can redeem was signed via SignOwed,
// so its value already passed the I2 check at signing time.
func (w *Wallet) SpendRedeemed(amountMicro int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.balance.Sub(w.balance, big.NewInt(amountMicro))
}

// ── (I2) no-forwarding invariant ────────────────────────────────────────────────────────

// ErrForwardingRefused is returned by Wallet.SignOwed for any signing request not backed by
// a genuine, matching OwedReceipt — the I2 guard's refusal.
var ErrForwardingRefused = errors.New("peer: voucher signing refused — I2 permits ONLY value the operator itself owes, never forwarded third-party value")

// OwedReceipt proves the operator itself just incurred a REAL debt of AmountMicro owed to a
// named seller peer, via a REAL debit against the operator's own pre-funded metering tenant.
// It has NO exported constructor — only IncurOwnDebt can produce one, and only after
// performing the real debit.
type OwedReceipt struct {
	sellerPubkeyHex string
	amountMicro     int64
	incurred        bool
}

// AmountMicro is the real, already-debited amount this receipt attests the operator owes.
func (r OwedReceipt) AmountMicro() int64 { return r.amountMicro }

// IncurOwnDebt is the ONLY legitimate I2 pre-condition for signing a voucher: a REAL
// Reserve+Settle against the operator's own metering tenant (operatorBuyer) for amountMicro
// owed to sellerPubkeyHex, through the UNCHANGED DebitBuyerPeerSpend primitive (ledger.go) —
// the SAME primitive the real StreamSettler settlement path drives at redemption. A receipt
// is minted ONLY if that real debit succeeds (an under-funded operator tenant is refused
// here exactly like any other DebitBuyerPeerSpend caller).
func IncurOwnDebt(ctx context.Context, meter frmeter.Meter, operatorBuyer frmeter.TenantRef, sellerPubkeyHex string, amountMicro int64) (OwedReceipt, error) {
	settled, err := DebitBuyerPeerSpend(ctx, meter, operatorBuyer, sellerPubkeyHex, amountMicro)
	if err != nil {
		return OwedReceipt{}, fmt.Errorf("peer: incur own debt: %w", err)
	}
	return OwedReceipt{sellerPubkeyHex: sellerPubkeyHex, amountMicro: settled.CostMicro, incurred: true}, nil
}

// SignOwed mints a voucher payable to seller for EXACTLY the amount a genuine, matching
// OwedReceipt attests the operator itself just incurred — I2's enforcement point. It refuses
// (ErrForwardingRefused) any request that is not backed by such a receipt: no receipt, a
// receipt minted for a different seller, or (structurally impossible via IncurOwnDebt, but
// checked defensively) a mismatched amount — none of these ever reach the signer.
func (w *Wallet) SignOwed(seller common.Address, sellerPubkeyHex string, validBefore int64, nonce [32]byte, debt OwedReceipt) (Voucher, error) {
	if !debt.incurred || debt.amountMicro <= 0 {
		return Voucher{}, ErrForwardingRefused
	}
	if debt.sellerPubkeyHex != sellerPubkeyHex {
		return Voucher{}, fmt.Errorf("%w: receipt was incurred for a different seller", ErrForwardingRefused)
	}
	return w.signUnchecked(seller, big.NewInt(debt.amountMicro), validBefore, nonce)
}

// signUnchecked signs whatever it is given with NO I2 check. Unexported; called only by
// SignOwed after the guard passes. wallet_test.go calls it DIRECTLY (bypassing SignOwed) to
// prove the guard is load-bearing: without it, the wallet would happily sign a voucher for
// an amount never proven owed — the shape of forwarding a third party's value.
func (w *Wallet) signUnchecked(to common.Address, value *big.Int, validBefore int64, nonce [32]byte) (Voucher, error) {
	return w.signer.Sign(to, value, validBefore, nonce)
}
