package metering_test

// Reference-keyed idempotency + the money-out Debit primitive, proven across EVERY
// backend the meter runs over: memory and SQLite always; Postgres and Azure Table
// Storage whenever a real engine is reachable (a supplied DSN, else a throwaway docker
// container) — RUN, never silently skipped. The properties under test are the money
// core's exactly-once guarantees:
//
//   - Credit with a reference applies ONCE; a second call with the SAME reference is a
//     no-op (a redelivered payment webhook credits exactly once); distinct references
//     both apply; an empty reference is non-idempotent (every call deposits).
//   - Debit (money-out) subtracts under CAS, REFUSES to go below zero (ErrInsufficient,
//     balance unchanged — a payout can never exceed the accrued balance), and is
//     reference-idempotent (a retried payout withdraws once).
//   - The applied-reference guard is DURABLE: it survives a close+reopen on every durable
//     backend, so a webhook/payout redelivery after a restart still applies once.
//   - The guard is ATOMIC with the balance mutation: N goroutines racing the same
//     reference move the balance exactly once.

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/3dl-dev/freerouter/metering"
)

// backendCase names a backend and how to (re)open a Runtime over it. reopen must return
// a config pointing at the SAME durable state on every call (so a close+reopen reads it
// back); memory returns a fresh empty store each call and sets durable=false.
type backendCase struct {
	name    string
	durable bool
	config  func(t *testing.T) metering.RuntimeConfig
}

// backendCases yields one case per backend. Postgres/Table call their require* helper
// INSIDE config so only those subtests skip when the engine is unreachable; memory and
// SQLite always run. Each durable case pins a stable DSN for the whole subtest so a
// reopen lands on the same state.
func backendCases(t *testing.T) []backendCase {
	t.Helper()
	return []backendCase{
		{
			name:    "memory",
			durable: false,
			config: func(_ *testing.T) metering.RuntimeConfig {
				return metering.RuntimeConfig{Backend: metering.BackendMemory}
			},
		},
		{
			name:    "sqlite",
			durable: true,
			config: func(t *testing.T) metering.RuntimeConfig {
				dsn := filepath.Join(t.TempDir(), "idem.db")
				return metering.RuntimeConfig{Backend: metering.BackendSQLite, DSN: dsn}
			},
		},
		{
			name:    "postgres",
			durable: true,
			config: func(t *testing.T) metering.RuntimeConfig {
				return metering.RuntimeConfig{Backend: metering.BackendPostgres, DSN: requirePostgres(t)}
			},
		},
		{
			name:    "tablestorage",
			durable: true,
			config: func(t *testing.T) metering.RuntimeConfig {
				return metering.RuntimeConfig{Backend: metering.BackendTableStorage, DSN: requireAzurite(t)}
			},
		},
	}
}

// balanceOf reads a billing account's balance through the public account-id read.
func mustBalance(t *testing.T, rt *metering.Runtime, acct string) int64 {
	t.Helper()
	bal, err := rt.BalanceOf(context.Background(), acct)
	if err != nil {
		t.Fatalf("balance of %q: %v", acct, err)
	}
	return bal.BalanceMicro
}

// TestReferenceIdempotentCreditDebit drives the full money-in/money-out contract on each
// backend against one seeded account.
func TestReferenceIdempotentCreditDebit(t *testing.T) {
	for _, bc := range backendCases(t) {
		bc := bc
		t.Run(bc.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := bc.config(t) // may t.Skip for an unreachable engine
			rt, err := metering.Open(cfg)
			if err != nil {
				t.Fatalf("open %s: %v", bc.name, err)
			}
			defer rt.Close()

			const acct = "money-acct"
			if err := rt.SeedBillingRoot(ctx, acct, "sandbox", 0, 0); err != nil {
				t.Fatalf("seed: %v", err)
			}

			// --- Credit: once per reference ---
			if err := rt.Credit(ctx, acct, 1_000_000, "ref-A"); err != nil {
				t.Fatalf("credit ref-A: %v", err)
			}
			if got := mustBalance(t, rt, acct); got != 1_000_000 {
				t.Fatalf("after credit ref-A balance = %d, want 1_000_000", got)
			}
			// Duplicate reference is a NO-OP (redelivered webhook).
			if err := rt.Credit(ctx, acct, 1_000_000, "ref-A"); err != nil {
				t.Fatalf("duplicate credit ref-A: %v", err)
			}
			if got := mustBalance(t, rt, acct); got != 1_000_000 {
				t.Fatalf("after DUPLICATE credit ref-A balance = %d, want unchanged 1_000_000", got)
			}
			// A distinct reference applies.
			if err := rt.Credit(ctx, acct, 500_000, "ref-B"); err != nil {
				t.Fatalf("credit ref-B: %v", err)
			}
			if got := mustBalance(t, rt, acct); got != 1_500_000 {
				t.Fatalf("after credit ref-B balance = %d, want 1_500_000", got)
			}
			// Empty reference is non-idempotent: two calls both apply.
			if err := rt.Credit(ctx, acct, 250_000, ""); err != nil {
				t.Fatalf("credit empty#1: %v", err)
			}
			if err := rt.Credit(ctx, acct, 250_000, ""); err != nil {
				t.Fatalf("credit empty#2: %v", err)
			}
			if got := mustBalance(t, rt, acct); got != 2_000_000 {
				t.Fatalf("after two empty-ref credits balance = %d, want 2_000_000", got)
			}

			// --- Debit: money-out, floored at zero, reference-idempotent ---
			if err := rt.Debit(ctx, acct, 500_000, "pay-1"); err != nil {
				t.Fatalf("debit pay-1: %v", err)
			}
			if got := mustBalance(t, rt, acct); got != 1_500_000 {
				t.Fatalf("after debit pay-1 balance = %d, want 1_500_000", got)
			}
			// Duplicate payout reference is a NO-OP.
			if err := rt.Debit(ctx, acct, 500_000, "pay-1"); err != nil {
				t.Fatalf("duplicate debit pay-1: %v", err)
			}
			if got := mustBalance(t, rt, acct); got != 1_500_000 {
				t.Fatalf("after DUPLICATE debit pay-1 balance = %d, want unchanged 1_500_000", got)
			}
			// Over-balance debit is REFUSED (ErrInsufficient), balance untouched.
			err = rt.Debit(ctx, acct, 9_999_999, "pay-toobig")
			if !errors.Is(err, metering.ErrInsufficient) {
				t.Fatalf("over-balance debit err = %v, want ErrInsufficient", err)
			}
			if got := mustBalance(t, rt, acct); got != 1_500_000 {
				t.Fatalf("after refused debit balance = %d, want unchanged 1_500_000", got)
			}
			// Drain to exactly zero, then a 1µ debit is refused (never negative).
			if err := rt.Debit(ctx, acct, 1_500_000, "pay-2"); err != nil {
				t.Fatalf("debit pay-2 to zero: %v", err)
			}
			if got := mustBalance(t, rt, acct); got != 0 {
				t.Fatalf("after debit pay-2 balance = %d, want 0", got)
			}
			if err := rt.Debit(ctx, acct, 1, "pay-3"); !errors.Is(err, metering.ErrInsufficient) {
				t.Fatalf("debit below zero err = %v, want ErrInsufficient", err)
			}
			if got := mustBalance(t, rt, acct); got != 0 {
				t.Fatalf("after refused below-zero debit balance = %d, want 0", got)
			}
		})
	}
}

// TestAppliedReferenceSurvivesRestart proves the idempotency guard is DURABLE on every
// durable backend: a reference applied before a close+reopen is still recognised after,
// so a webhook/payout redelivery arriving on a fresh process still applies exactly once.
func TestAppliedReferenceSurvivesRestart(t *testing.T) {
	for _, bc := range backendCases(t) {
		if !bc.durable {
			continue
		}
		bc := bc
		t.Run(bc.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := bc.config(t) // stable DSN for the whole subtest; may t.Skip

			const acct = "restart-acct"

			rt1, err := metering.Open(cfg)
			if err != nil {
				t.Fatalf("open rt1: %v", err)
			}
			if err := rt1.SeedBillingRoot(ctx, acct, "sandbox", 0, 0); err != nil {
				t.Fatalf("seed: %v", err)
			}
			if err := rt1.Credit(ctx, acct, 1_000_000, "ref-persist"); err != nil {
				t.Fatalf("credit ref-persist: %v", err)
			}
			if err := rt1.Debit(ctx, acct, 400_000, "pay-persist"); err != nil {
				t.Fatalf("debit pay-persist: %v", err)
			}
			if got := mustBalance(t, rt1, acct); got != 600_000 {
				t.Fatalf("pre-restart balance = %d, want 600_000", got)
			}
			if err := rt1.Close(); err != nil {
				t.Fatalf("close rt1: %v", err)
			}

			// Reopen the SAME durable state — a cold start.
			rt2, err := metering.Open(cfg)
			if err != nil {
				t.Fatalf("open rt2: %v", err)
			}
			defer rt2.Close()

			// The credit reference is remembered: a redelivery after restart is a no-op.
			if err := rt2.Credit(ctx, acct, 1_000_000, "ref-persist"); err != nil {
				t.Fatalf("post-restart duplicate credit: %v", err)
			}
			// The debit reference is remembered too.
			if err := rt2.Debit(ctx, acct, 400_000, "pay-persist"); err != nil {
				t.Fatalf("post-restart duplicate debit: %v", err)
			}
			if got := mustBalance(t, rt2, acct); got != 600_000 {
				t.Fatalf("post-restart balance = %d, want unchanged 600_000 (applied refs persisted)", got)
			}
			// A NEW reference after restart still applies normally.
			if err := rt2.Credit(ctx, acct, 100_000, "ref-after"); err != nil {
				t.Fatalf("post-restart new credit: %v", err)
			}
			if got := mustBalance(t, rt2, acct); got != 700_000 {
				t.Fatalf("post-restart new-ref balance = %d, want 700_000", got)
			}
		})
	}
}

// TestConcurrentSameReferenceCreditsOnce hammers ONE account with N goroutines all
// crediting the SAME reference. The reference guard is atomic with the balance mutation,
// so exactly one wins: the balance must move by the amount exactly once, no matter how
// many callers raced (exactly-once under a redelivery storm).
func TestConcurrentSameReferenceCreditsOnce(t *testing.T) {
	for _, bc := range backendCases(t) {
		bc := bc
		t.Run(bc.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := bc.config(t) // may t.Skip
			rt, err := metering.Open(cfg)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer rt.Close()

			const acct = "race-acct"
			if err := rt.SeedBillingRoot(ctx, acct, "sandbox", 0, 0); err != nil {
				t.Fatalf("seed: %v", err)
			}

			const routines = 24
			var wg sync.WaitGroup
			wg.Add(routines)
			errs := make(chan error, routines)
			for i := 0; i < routines; i++ {
				go func() {
					defer wg.Done()
					// All race the SAME reference; every call must return success
					// (either it applied, or it observed the applied no-op).
					if err := rt.Credit(ctx, acct, 1_000_000, "ref-race"); err != nil {
						errs <- err
					}
				}()
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Fatalf("concurrent credit errored: %v", err)
			}
			if got := mustBalance(t, rt, acct); got != 1_000_000 {
				t.Fatalf("after %d concurrent same-reference credits balance = %d, want 1_000_000 (applied exactly once)", routines, got)
			}
		})
	}
}
