package provision_test

// GROUND SOURCE (real SQLite, nothing mocked at the store/seam boundary): the Provisioner
// MONEY SEAM — the money-in (CreditWallet) and money-out (Disburse) legs a real payment /
// payout rail calls, both reference-idempotent through the linked ledger's CAS. Proves:
//   1. CreditWallet credits an already-resolved billing account, returns the updated
//      balance, and is idempotent on its reference (a redelivered webhook credits once).
//   2. Disburse decrements a provider account, REFUSES to exceed the accrued balance
//      (ErrInsufficient, balance untouched — payout ≤ balance), and is reference-idempotent
//      (a retried payout withdraws once). It is the inverse of AccrueProviderEarning.
//   3. Both refuse a non-positive amount or an empty account id — no phantom money move.

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/provision"
)

func provBalance(t *testing.T, d *metering.Runtime, acct string) int64 {
	t.Helper()
	bal, err := d.BalanceOf(context.Background(), acct)
	if err != nil {
		t.Fatalf("balance of %q: %v", acct, err)
	}
	return bal.BalanceMicro
}

// TestCreditWalletCreditsResolvedAccountIdempotently — the money-in leg. A captured
// payment credits a billing account by id (no TenantRef); the same reference credits once.
func TestCreditWalletCreditsResolvedAccountIdempotently(t *testing.T) {
	ctx := context.Background()
	d := openRuntime(t, filepath.Join(t.TempDir(), "meter.db"))
	defer d.Close()
	p := provision.NewDev(d, d.Meter, provision.WithParentAccountID("op-root"))

	// A consumer signs up (its account is its own billing terminus, wallet at zero).
	cons, err := p.Signup(ctx, "Beta Buyer")
	if err != nil {
		t.Fatalf("signup: %v", err)
	}

	// First webhook delivery credits the wallet; the returned balance reflects it.
	bal, err := p.CreditWallet(ctx, cons.AccountID, 1_000_000, "polar:evt-1")
	if err != nil {
		t.Fatalf("credit wallet: %v", err)
	}
	if bal.BillingAccountID != cons.AccountID || bal.BalanceMicro != 1_000_000 {
		t.Fatalf("returned balance = %+v, want account %q at 1_000_000", bal, cons.AccountID)
	}

	// A REDELIVERY of the same webhook (same reference) is a no-op — credits exactly once.
	bal2, err := p.CreditWallet(ctx, cons.AccountID, 1_000_000, "polar:evt-1")
	if err != nil {
		t.Fatalf("duplicate credit wallet: %v", err)
	}
	if bal2.BalanceMicro != 1_000_000 {
		t.Fatalf("after duplicate webhook balance = %d, want unchanged 1_000_000", bal2.BalanceMicro)
	}

	// A distinct payment (distinct reference) applies.
	if _, err := p.CreditWallet(ctx, cons.AccountID, 500_000, "polar:evt-2"); err != nil {
		t.Fatalf("credit wallet evt-2: %v", err)
	}
	if got := provBalance(t, d, cons.AccountID); got != 1_500_000 {
		t.Fatalf("after second payment balance = %d, want 1_500_000", got)
	}

	// Guard rails.
	if _, err := p.CreditWallet(ctx, cons.AccountID, 0, "x"); err == nil {
		t.Fatal("credit of 0 must error")
	}
	if _, err := p.CreditWallet(ctx, "", 100, "x"); err == nil {
		t.Fatal("credit with no account id must error")
	}
}

// TestDisburseDecrementsRefusesOverBalanceIdempotent — the money-out leg. A payout
// withdraws from a provider's accrued balance, never below zero, exactly once per reference.
func TestDisburseDecrementsRefusesOverBalanceIdempotent(t *testing.T) {
	ctx := context.Background()
	d := openRuntime(t, filepath.Join(t.TempDir(), "meter.db"))
	defer d.Close()
	p := provision.NewDev(d, d.Meter, provision.WithParentAccountID("op-root"))

	prov, err := p.SignupProvider(ctx, "Acme Inference")
	if err != nil {
		t.Fatalf("signup provider: %v", err)
	}
	// Accrue earnings the provider will later withdraw (the inverse leg).
	if err := p.AccrueProviderEarning(ctx, prov.AccountID, 1_000_000); err != nil {
		t.Fatalf("accrue: %v", err)
	}

	// A payout withdraws its ledger leg.
	if err := p.Disburse(ctx, prov.AccountID, 400_000, "payout-1"); err != nil {
		t.Fatalf("disburse payout-1: %v", err)
	}
	if got := provBalance(t, d, prov.AccountID); got != 600_000 {
		t.Fatalf("after payout-1 balance = %d, want 600_000", got)
	}
	// A retried payout (same reference) withdraws exactly once.
	if err := p.Disburse(ctx, prov.AccountID, 400_000, "payout-1"); err != nil {
		t.Fatalf("retried disburse payout-1: %v", err)
	}
	if got := provBalance(t, d, prov.AccountID); got != 600_000 {
		t.Fatalf("after RETRIED payout-1 balance = %d, want unchanged 600_000", got)
	}

	// A payout larger than the accrued balance is REFUSED (never negative), balance untouched.
	err = p.Disburse(ctx, prov.AccountID, 9_999_999, "payout-toobig")
	if !errors.Is(err, metering.ErrInsufficient) {
		t.Fatalf("over-balance disburse err = %v, want ErrInsufficient", err)
	}
	if got := provBalance(t, d, prov.AccountID); got != 600_000 {
		t.Fatalf("after refused payout balance = %d, want unchanged 600_000", got)
	}

	// Withdraw the remainder to exactly zero.
	if err := p.Disburse(ctx, prov.AccountID, 600_000, "payout-2"); err != nil {
		t.Fatalf("disburse payout-2 to zero: %v", err)
	}
	if got := provBalance(t, d, prov.AccountID); got != 0 {
		t.Fatalf("after payout-2 balance = %d, want 0", got)
	}

	// Guard rails.
	if err := p.Disburse(ctx, prov.AccountID, 0, "x"); err == nil {
		t.Fatal("disburse of 0 must error")
	}
	if err := p.Disburse(ctx, "", 100, "x"); err == nil {
		t.Fatal("disburse with no account id must error")
	}
}
