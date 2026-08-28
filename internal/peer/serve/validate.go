package serve

import (
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/3dl-dev/freerouter/internal/peer"
)

// redeemStore records nonces already finalized (submitted for on-chain redemption) for a buyer,
// PERSISTING across that buyer's ServeStream calls. An EIP-3009 nonce is single-use per `from`
// account on-chain, so a nonce redeemed on one stream MUST be rejected in-memory when replayed on
// a LATER stream of the same buyer — not merely caught by on-chain single-use at close. This is
// the fix for the secondary audit finding: the redeemed-nonce store previously lived on the
// per-ServeStream VoucherValidator (fresh every call), making it per-stream, not per-buyer. One
// instance lives on the Server and is shared by every ServeStream it drives (like guard.go's
// per-peer state); it is keyed per buyer `from` wallet so distinct buyers never collide.
// Concurrency-safe.
type redeemStore struct {
	mu   sync.Mutex
	seen map[common.Address]map[[32]byte]bool
}

func newRedeemStore() *redeemStore {
	return &redeemStore{seen: make(map[common.Address]map[[32]byte]bool)}
}

// redeemed reports whether (from, nonce) has already been finalized for this buyer.
func (s *redeemStore) redeemed(from common.Address, nonce [32]byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.seen[from]
	if m == nil {
		return false
	}
	return m[nonce]
}

// markRedeemed records (from, nonce) as finalized so any later replay — this stream or a future
// one for the same buyer — is rejected.
func (s *redeemStore) markRedeemed(from common.Address, nonce [32]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.seen[from]
	if m == nil {
		m = make(map[[32]byte]bool)
		s.seen[from] = m
	}
	m[nonce] = true
}

// Voucher-validation failures (federation seller-serve §1d). Distinct so a test proves the
// EXACT reason a bad voucher halted the stream, and so the gate can react per-reason.
var (
	ErrVoucherDomain     = errors.New("serve: voucher domain/chain does not match this instance's settlement mode")
	ErrVoucherSigner     = errors.New("serve: voucher signer does not recover to the peer's bound wallet")
	ErrVoucherPayee      = errors.New("serve: voucher `to` is not this seller's payout address")
	ErrVoucherExpired    = errors.New("serve: voucher validBefore is not fresh")
	ErrVoucherRollback   = errors.New("serve: voucher value does not strictly increase for its (from,nonce)")
	ErrVoucherReplay     = errors.New("serve: voucher reuses a nonce already redeemed for this buyer")
	ErrVoucherUndercover = errors.New("serve: voucher value does not cover the tokens delivered at the agreed price")
)

// nonceKey keys the seller's highest-seen store by (from,nonce) — the pair EIP-3009 makes
// single-use on-chain, and the unit within which the buyer escalates cumulative value.
type nonceKey struct {
	from  common.Address
	nonce [32]byte
}

// VoucherValidator holds the seller's OWN state for validating a stream of incoming vouchers
// from ONE buyer, and tracks cumulative authorized value in a way that is INVARIANT to the
// buyer's settlement cadence (whether it keeps one nonce for the whole stream and escalates
// cumulative value, or rolls a fresh nonce per window with a resetting window-relative value):
// in both cadences the total authorized = redeemed-prior-nonces + current-nonce-highest.
//
// It enforces, per voucher:
//   - domain/chainID match this instance's mode (cross-mode isolation);
//   - signer recovers to the peer's BOUND wallet (identity binding, ad.go);
//   - `to` == this seller's payout address;
//   - validBefore fresh;
//   - value STRICTLY increases per (from,nonce) in the highest-seen store (rollback defense);
//   - the nonce is not one already redeemed for this buyer (replay defense);
//   - cumulative authorized value covers the tokens delivered at the agreed price.
//
// CRITICAL: a valid signature is NOT money. EIP-3009 checks balance only at REDEEM, so a
// well-formed covering voucher can still bounce. That is why the gate redeems promptly and the
// Guard bounds cross-stream at-risk exposure — validation here proves the AUTHORIZATION, not
// the funds.
type VoucherValidator struct {
	Wallet common.Address     // the peer's bound settlement wallet (voucher `from`)
	Payout common.Address     // this seller's payout address (voucher `to`)
	Domain peer.EIP3009Domain // this instance's expected EIP-712 domain (mode + chain)
	Price  *big.Int           // µUSD owed per completion token (the agreed price)
	Now    func() time.Time

	highest map[nonceKey]*big.Int // (from,nonce) -> highest value seen (strict-increase)
	// store holds nonces already finalized/redeemed for this buyer, PERSISTING across the buyer's
	// streams (per-buyer, not per-stream). Injected by the Server; a standalone validator (unit
	// tests) gets a private one.
	store *redeemStore

	// current-nonce accounting (cadence-invariant cumulative)
	curNonce   [32]byte
	haveNonce  bool
	curVoucher *peer.Voucher // highest voucher of the current nonce (redeemed on roll/close)
	paidFloor  *big.Int      // sum of finalized prior nonces' highest values (µUSD)
}

func newVoucherValidator(wallet, payout common.Address, domain peer.EIP3009Domain, price *big.Int, now func() time.Time, store *redeemStore) *VoucherValidator {
	if store == nil {
		// A standalone validator (unit tests) owns a private per-buyer store; ServeStream passes
		// the Server's shared store so redeemed nonces persist across the buyer's streams.
		store = newRedeemStore()
	}
	return &VoucherValidator{
		Wallet:    wallet,
		Payout:    payout,
		Domain:    domain,
		Price:     price,
		Now:       now,
		highest:   make(map[nonceKey]*big.Int),
		store:     store,
		paidFloor: new(big.Int),
	}
}

func (v *VoucherValidator) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

// domainEqual compares two EIP-712 domains field-by-field — the cross-mode/chain isolation
// check. A voucher minted for a DIFFERENT USDC deployment, chain, or token version does not
// match this instance's mode and is refused, exactly as the buyer side isolates settlement
// modes at discovery time.
func domainEqual(a, b peer.EIP3009Domain) bool {
	if a.Name != b.Name || a.Version != b.Version {
		return false
	}
	if (a.ChainID == nil) != (b.ChainID == nil) {
		return false
	}
	if a.ChainID != nil && a.ChainID.Cmp(b.ChainID) != 0 {
		return false
	}
	return a.VerifyingContract == b.VerifyingContract
}

// ingest validates one incoming voucher and folds it into the cumulative authorized total. It
// returns the total authorized µUSD after this voucher, plus any newly-FINALIZED voucher (the
// prior nonce's highest, when this voucher rolls to a new nonce) that the caller should redeem
// promptly and credit. A validation failure returns a typed error and leaves state unchanged
// enough that the stream halts.
func (v *VoucherValidator) ingest(vc peer.Voucher) (authorizedMicro *big.Int, finalized *peer.Voucher, err error) {
	// 1. domain / chain — cross-mode isolation.
	if !domainEqual(vc.Domain, v.Domain) {
		return nil, nil, ErrVoucherDomain
	}
	// 2. validBefore fresh (EIP-3009 rejects an expired authorization at redeem; reject early).
	if vc.ValidBefore == nil || vc.ValidBefore.Sign() <= 0 || vc.ValidBefore.Int64() <= v.now().Unix() {
		return nil, nil, ErrVoucherExpired
	}
	// 3. signer recovers to the bound wallet — identity binding.
	signer, rerr := vc.Recover()
	if rerr != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrVoucherSigner, rerr)
	}
	if signer != v.Wallet {
		return nil, nil, fmt.Errorf("%w: recovered %s, bound %s", ErrVoucherSigner, signer, v.Wallet)
	}
	// The `from` field must also BE the bound wallet (a signature over a mismatched `from`
	// would recover to a different address, but guard against a signer==wallet yet from!=wallet
	// voucher, which would redeem from the wrong account on-chain).
	if vc.From != v.Wallet {
		return nil, nil, fmt.Errorf("%w: from %s != bound %s", ErrVoucherSigner, vc.From, v.Wallet)
	}
	// 4. payee — the voucher must pay THIS seller.
	if vc.To != v.Payout {
		return nil, nil, fmt.Errorf("%w: to %s, payout %s", ErrVoucherPayee, vc.To, v.Payout)
	}
	if vc.Value == nil || vc.Value.Sign() < 0 {
		return nil, nil, ErrVoucherRollback
	}

	// 5. replay: a nonce already finalized/redeemed for this buyer can never return — checked
	//    against the PER-BUYER store, so a nonce redeemed on an EARLIER stream is rejected here,
	//    not only by on-chain single-use at close.
	if v.store.redeemed(v.Wallet, vc.Nonce) {
		return nil, nil, fmt.Errorf("%w: nonce %x", ErrVoucherReplay, vc.Nonce[:6])
	}

	// 6. nonce roll: a NEW nonce finalizes the prior one (its highest is now owed and locked
	//    into paidFloor; the caller redeems it promptly and credits it).
	if v.haveNonce && vc.Nonce != v.curNonce {
		finalized = v.curVoucher
		if v.curVoucher != nil {
			v.paidFloor = new(big.Int).Add(v.paidFloor, v.curVoucher.Value)
			v.store.markRedeemed(v.Wallet, v.curNonce)
		}
		v.haveNonce = false
		v.curVoucher = nil
	}

	// 7. strict increase within (from,nonce) — rollback/replay-lower defense.
	key := nonceKey{from: vc.From, nonce: vc.Nonce}
	if prev, ok := v.highest[key]; ok && vc.Value.Cmp(prev) <= 0 {
		return nil, nil, fmt.Errorf("%w: value %s <= seen %s", ErrVoucherRollback, vc.Value, prev)
	}
	v.highest[key] = new(big.Int).Set(vc.Value)

	// Adopt as the current nonce's highest.
	v.curNonce = vc.Nonce
	v.haveNonce = true
	cp := vc
	v.curVoucher = &cp

	authorizedMicro = new(big.Int).Add(v.paidFloor, vc.Value)
	return authorizedMicro, finalized, nil
}

// finalTail returns the still-open current-nonce voucher to redeem+credit at stream close, and
// marks its nonce redeemed. nil if nothing is open.
func (v *VoucherValidator) finalTail() *peer.Voucher {
	if !v.haveNonce || v.curVoucher == nil {
		return nil
	}
	tail := v.curVoucher
	v.store.markRedeemed(v.Wallet, v.curNonce)
	v.haveNonce = false
	v.curVoucher = nil
	return tail
}
