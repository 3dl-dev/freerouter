package peer

// GROUND SOURCE (real linked in-memory metering.Runtime + real Provisioner, nothing mocked
// at the meter boundary): freerouter-6bc's operator wallet invariants. Both I1 (funding
// source) and I2 (no forwarding) are proved BOTH ways — guard present -> bad request refused;
// guard short-circuited (the *Unchecked twin, called directly) -> the SAME bad request
// passes — so the tests demonstrate the guard is load-bearing, not merely present. The "bad"
// inputs are injected through the REAL funding-source/balance path (a real DevProvisioner
// backed by a real metering.Runtime; SweepRealizedMargin performs a REAL Disburse, IncurOwnDebt
// performs a REAL Reserve+Settle), never by hand-editing a guard's internals.

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/provision"
)

func devWallet(t *testing.T) *Wallet {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return NewWallet(key, testDomain())
}

// ── I1: funding source ──────────────────────────────────────────────────────────────────

// TestWallet_I1_MarginSweep_Allowed proves the ALLOW side: a REAL realized-margin sweep
// (Disburse against a real accrued-margin account, seeded through the SAME
// AccrueProviderEarning primitive accrual.go uses for real settled spread) funds the wallet,
// and the operator's own margin account balance drops by exactly the swept amount — real
// money moved, not a label accepted.
func TestWallet_I1_MarginSweep_Allowed(t *testing.T) {
	ctx := context.Background()
	rt, err := metering.Open(metering.RuntimeConfig{})
	if err != nil {
		t.Fatalf("open metering runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	prov := provision.NewDev(rt, rt.Meter)

	// The operator's own margin account — provisioned the SAME way any provider tenant is
	// (SignupProvider), and credited real settled spread the SAME way accrual.go credits a
	// local provider's share (AccrueProviderEarning) — simulating margin that has ALREADY
	// fiat-settled via Polar, per design R3.
	opSignup, err := prov.SignupProvider(ctx, "operator-own-margin")
	if err != nil {
		t.Fatalf("signup operator margin account: %v", err)
	}
	const realizedMargin = int64(2_000_000) // $2.00 of real settled spread
	if err := prov.AccrueProviderEarning(ctx, opSignup.AccountID, realizedMargin); err != nil {
		t.Fatalf("accrue realized margin: %v", err)
	}

	w := devWallet(t)
	if got := w.Balance().Int64(); got != 0 {
		t.Fatalf("wallet balance before funding = %d, want 0", got)
	}

	const sweepAmount = int64(1_500_000) // $1.50 — less than the full accrued margin
	receipt, err := SweepRealizedMargin(ctx, prov, opSignup.AccountID, sweepAmount, "sweep-1")
	if err != nil {
		t.Fatalf("sweep realized margin: %v", err)
	}
	if err := w.Fund(FundRequest{AmountMicro: sweepAmount, Receipt: receipt}); err != nil {
		t.Fatalf("fund wallet from a genuine margin sweep: %v", err)
	}
	if got := w.Balance().Int64(); got != sweepAmount {
		t.Fatalf("wallet balance after sweep-funding = %d, want %d", got, sweepAmount)
	}

	// The margin account's REAL balance dropped by exactly what was swept — read back
	// through the seam, not re-derived from the sweep code itself.
	opTenant, err := rt.Meter.Resolve(ctx, opSignup.Bearer)
	if err != nil {
		t.Fatalf("resolve operator tenant: %v", err)
	}
	opBal, err := rt.Meter.Balance(ctx, opTenant)
	if err != nil {
		t.Fatalf("read operator margin balance: %v", err)
	}
	if want := realizedMargin - sweepAmount; opBal.BalanceMicro != want {
		t.Fatalf("operator margin balance after sweep = %d, want %d", opBal.BalanceMicro, want)
	}
}

// TestWallet_I1_UnderAccruedMargin_SweepRefused proves the sweep itself is a REAL debit, not
// bookkeeping this package controls: sweeping more than the operator's account has actually
// accrued is refused by the real ledger, and the wallet is never funded.
func TestWallet_I1_UnderAccruedMargin_SweepRefused(t *testing.T) {
	ctx := context.Background()
	rt, err := metering.Open(metering.RuntimeConfig{})
	if err != nil {
		t.Fatalf("open metering runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	prov := provision.NewDev(rt, rt.Meter)

	opSignup, err := prov.SignupProvider(ctx, "underfunded-operator-margin")
	if err != nil {
		t.Fatalf("signup: %v", err)
	}
	if err := prov.AccrueProviderEarning(ctx, opSignup.AccountID, 100); err != nil { // $0.0001
		t.Fatalf("accrue: %v", err)
	}

	if _, err := SweepRealizedMargin(ctx, prov, opSignup.AccountID, 1_000_000, "sweep-over"); err == nil {
		t.Fatalf("expected an under-accrued margin sweep to be refused, got nil error")
	}
}

// TestWallet_I1_UserTopUpShaped_Rejected is the REJECTION control: a user-top-up-shaped
// funding attempt — a bare amount with NO real margin sweep behind it (the zero-value
// Receipt a caller gets by simply constructing FundRequest{AmountMicro: X} without ever
// calling SweepRealizedMargin, exactly the shape of "credit this wallet because a user paid
// us") — is refused, and the wallet balance is untouched.
func TestWallet_I1_UserTopUpShaped_Rejected(t *testing.T) {
	w := devWallet(t)

	err := w.Fund(FundRequest{AmountMicro: 5_000_000}) // no Receipt — the user-topup shape
	if err == nil {
		t.Fatalf("expected a user-top-up-shaped funding attempt to be refused, got nil")
	}
	if !errors.Is(err, ErrFundingSourceForbidden) {
		t.Fatalf("expected ErrFundingSourceForbidden, got: %v", err)
	}
	if got := w.Balance().Int64(); got != 0 {
		t.Fatalf("wallet balance after a refused top-up = %d, want 0 (untouched)", got)
	}
}

// TestWallet_I1_MismatchedReceiptAmount_Rejected proves the guard checks the receipt's OWN
// amount, not just its presence: a genuine sweep receipt for $1.00 cannot be replayed to
// fund $10.00 — a classic "inflate the request after getting a small real receipt" attack
// shape.
func TestWallet_I1_MismatchedReceiptAmount_Rejected(t *testing.T) {
	ctx := context.Background()
	rt, err := metering.Open(metering.RuntimeConfig{})
	if err != nil {
		t.Fatalf("open metering runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	prov := provision.NewDev(rt, rt.Meter)

	opSignup, err := prov.SignupProvider(ctx, "operator-margin-mismatch")
	if err != nil {
		t.Fatalf("signup: %v", err)
	}
	if err := prov.AccrueProviderEarning(ctx, opSignup.AccountID, 10_000_000); err != nil {
		t.Fatalf("accrue: %v", err)
	}
	receipt, err := SweepRealizedMargin(ctx, prov, opSignup.AccountID, 1_000_000, "sweep-small")
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}

	w := devWallet(t)
	err = w.Fund(FundRequest{AmountMicro: 10_000_000, Receipt: receipt}) // receipt only proves 1_000_000
	if err == nil {
		t.Fatalf("expected a mismatched-amount funding request to be refused, got nil")
	}
	if got := w.Balance().Int64(); got != 0 {
		t.Fatalf("wallet balance after a refused mismatched top-up = %d, want 0", got)
	}
}

// TestWallet_I1_GuardIsLoadBearing proves the I1 check in Wallet.Fund is what is actually
// doing the refusing — not a vacuous check the same bad input would have passed anyway.
// Guard PRESENT (Fund): the user-top-up-shaped request is refused and the balance stays 0.
// Guard SHORT-CIRCUITED (fundUnchecked, called directly, bypassing Fund entirely): the
// IDENTICAL amount lands and the balance moves — proving the guard, not some other
// incidental check, is what blocks the bad path.
func TestWallet_I1_GuardIsLoadBearing(t *testing.T) {
	const amount = int64(3_000_000)

	guarded := devWallet(t)
	if err := guarded.Fund(FundRequest{AmountMicro: amount}); err == nil {
		t.Fatalf("guard present: expected the user-top-up-shaped request to be refused")
	}
	if got := guarded.Balance().Int64(); got != 0 {
		t.Fatalf("guard present: balance = %d, want 0 (refused)", got)
	}

	unguarded := devWallet(t)
	unguarded.fundUnchecked(amount) // the SAME amount, guard bypassed
	if got := unguarded.Balance().Int64(); got != amount {
		t.Fatalf("guard short-circuited: balance = %d, want %d — the bypassed path should have let it through, proving Fund's check is the thing actually stopping it", got, amount)
	}
}

// ── I2: no forwarding ───────────────────────────────────────────────────────────────────

// TestWallet_I2_OwnDebt_SigningAllowed proves the ALLOW side: after a REAL debit against the
// operator's own pre-funded metering tenant (IncurOwnDebt -> DebitBuyerPeerSpend, the SAME
// primitive the real StreamSettler settlement path drives), the wallet signs a voucher for
// EXACTLY that debited amount, and the voucher verifies back to the wallet's own address.
func TestWallet_I2_OwnDebt_SigningAllowed(t *testing.T) {
	ctx := context.Background()
	rt, err := metering.Open(metering.RuntimeConfig{})
	if err != nil {
		t.Fatalf("open metering runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	prov := provision.NewDev(rt, rt.Meter)

	const sellerPubkey = "aa11bb22cc33dd44ee55ff6600112233445566778899aabbccddeeff001122"
	rt.SetPrice(SettlementPriceKey(sellerPubkey), PriceForSettlement)

	signup, err := prov.Signup(ctx, "operator-own-buyer-tenant")
	if err != nil {
		t.Fatalf("signup: %v", err)
	}
	buyerTenant, err := rt.Meter.Resolve(ctx, signup.Bearer)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if _, err := prov.TopUp(ctx, buyerTenant, 5_000_000); err != nil {
		t.Fatalf("pre-fund operator's own buyer tenant: %v", err)
	}

	const owedAmount = int64(750_000)
	debt, err := IncurOwnDebt(ctx, rt.Meter, buyerTenant, sellerPubkey, owedAmount)
	if err != nil {
		t.Fatalf("incur own debt: %v", err)
	}
	if got := debt.AmountMicro(); got != owedAmount {
		t.Fatalf("debt receipt amount = %d, want %d", got, owedAmount)
	}

	w := devWallet(t)
	seller := common.HexToAddress("0x00000000000000000000000000000000000000AA")
	nonce, err := NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	v, err := w.SignOwed(seller, sellerPubkey, 9_999_999_999, nonce, debt)
	if err != nil {
		t.Fatalf("sign a voucher for value the operator itself just incurred: %v", err)
	}
	if v.Value.Cmp(big.NewInt(owedAmount)) != 0 {
		t.Fatalf("signed voucher value = %s, want %d", v.Value, owedAmount)
	}
	signer, err := v.Recover()
	if err != nil {
		t.Fatalf("recover voucher signer: %v", err)
	}
	if signer != w.Address() {
		t.Fatalf("voucher was not signed by the wallet's own key")
	}
}

// TestWallet_I2_NoDebt_ForwardingRefused is the REJECTION control: attempting to sign a
// voucher with a bare zero-value OwedReceipt{} — the shape of "sign this for a third party,
// the operator was never proven to owe it" — is refused, and no voucher is produced.
func TestWallet_I2_NoDebt_ForwardingRefused(t *testing.T) {
	w := devWallet(t)
	seller := common.HexToAddress("0x00000000000000000000000000000000000000BB")
	nonce, err := NewNonce()
	if err != nil {
		t.Fatal(err)
	}

	_, err = w.SignOwed(seller, "some-seller-pubkey", 9_999_999_999, nonce, OwedReceipt{})
	if err == nil {
		t.Fatalf("expected a no-debt forwarding-shaped signing attempt to be refused, got nil")
	}
	if !errors.Is(err, ErrForwardingRefused) {
		t.Fatalf("expected ErrForwardingRefused, got: %v", err)
	}
}

// TestWallet_I2_DebtForDifferentSeller_ForwardingRefused proves the receipt is checked
// against the SPECIFIC seller it was incurred for: a real debt incurred owing seller A
// cannot be replayed to sign a voucher payable to seller B — exactly the "forward value to
// whoever asks" shape I2 forbids.
func TestWallet_I2_DebtForDifferentSeller_ForwardingRefused(t *testing.T) {
	ctx := context.Background()
	rt, err := metering.Open(metering.RuntimeConfig{})
	if err != nil {
		t.Fatalf("open metering runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	prov := provision.NewDev(rt, rt.Meter)

	const sellerAPubkey = "1111111111111111111111111111111111111111111111111111111111111a"
	rt.SetPrice(SettlementPriceKey(sellerAPubkey), PriceForSettlement)

	signup, err := prov.Signup(ctx, "operator-buyer-tenant-b")
	if err != nil {
		t.Fatalf("signup: %v", err)
	}
	buyerTenant, err := rt.Meter.Resolve(ctx, signup.Bearer)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if _, err := prov.TopUp(ctx, buyerTenant, 5_000_000); err != nil {
		t.Fatalf("fund: %v", err)
	}

	debtToA, err := IncurOwnDebt(ctx, rt.Meter, buyerTenant, sellerAPubkey, 250_000)
	if err != nil {
		t.Fatalf("incur debt to seller A: %v", err)
	}

	w := devWallet(t)
	sellerBAddr := common.HexToAddress("0x00000000000000000000000000000000000000CC")
	nonce, err := NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	// Attempt to sign a voucher payable to seller B, using the debt receipt that was
	// actually incurred owing seller A.
	_, err = w.SignOwed(sellerBAddr, "seller-b-pubkey-not-a", 9_999_999_999, nonce, debtToA)
	if err == nil {
		t.Fatalf("expected signing for a different seller than the one the debt was incurred for to be refused")
	}
	if !errors.Is(err, ErrForwardingRefused) {
		t.Fatalf("expected ErrForwardingRefused, got: %v", err)
	}
}

// TestWallet_I2_GuardIsLoadBearing proves the I2 check in Wallet.SignOwed is what is
// actually doing the refusing. Guard PRESENT (SignOwed): a no-debt forwarding-shaped
// request is refused. Guard SHORT-CIRCUITED (signUnchecked, called directly): the IDENTICAL
// requested amount and payee sign successfully — proving the guard, not the underlying
// Signer, is what blocks the bad path.
func TestWallet_I2_GuardIsLoadBearing(t *testing.T) {
	seller := common.HexToAddress("0x00000000000000000000000000000000000000DD")
	nonce, err := NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	forwardedValue := big.NewInt(9_000_000) // an amount never proven owed

	guarded := devWallet(t)
	if _, err := guarded.SignOwed(seller, "unowned-seller", 9_999_999_999, nonce, OwedReceipt{}); err == nil {
		t.Fatalf("guard present: expected a no-debt signing request to be refused")
	}

	unguarded := devWallet(t)
	v, err := unguarded.signUnchecked(seller, forwardedValue, 9_999_999_999, nonce) // guard bypassed
	if err != nil {
		t.Fatalf("guard short-circuited: unchecked sign should succeed (proving the guard, not the signer, blocks the bad path): %v", err)
	}
	if v.Value.Cmp(forwardedValue) != 0 {
		t.Fatalf("guard short-circuited: signed value = %s, want %s — the bypassed path let an unowed amount through", v.Value, forwardedValue)
	}
}

// ── (d) auto-provision ─────────────────────────────────────────────────────────────────

// TestLoadOrCreateDevKey_MintsThenReuses_NoSeedPhrase proves auto-provisioning: the first
// call with no existing keystore file mints a fresh key with zero human input; a second call
// against the SAME path loads the identical key back (persists across a "restart"), and a
// mainnet-shaped chain id is refused outright.
func TestLoadOrCreateDevKey_MintsThenReuses_NoSeedPhrase(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/wallet.key"

	key1, err := LoadOrCreateDevKey(path, 84532) // Base Sepolia
	if err != nil {
		t.Fatalf("mint dev key: %v", err)
	}
	addr1 := crypto.PubkeyToAddress(key1.PublicKey)

	key2, err := LoadOrCreateDevKey(path, 84532)
	if err != nil {
		t.Fatalf("reload dev key: %v", err)
	}
	addr2 := crypto.PubkeyToAddress(key2.PublicKey)

	if addr1 != addr2 {
		t.Fatalf("dev key was not stable across reload: %s != %s", addr1, addr2)
	}

	if _, err := LoadOrCreateDevKey(dir+"/mainnet.key", 8453); err == nil { // Base MAINNET chain id
		t.Fatalf("expected a mainnet-shaped chain id to be refused by the testnet-only dev keystore")
	}
}
