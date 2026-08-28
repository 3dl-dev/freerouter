package metering_test

// Ground-source proofs for the Azure Table Storage metering backend (freerouter-2e7),
// the scale-to-zero sibling of the SQLite/Postgres durability proofs. Every test runs
// against a REAL Table service (Azurite or real Azure via requireAzurite) — nothing is
// mocked at the store boundary. The three properties the money core depends on are
// asserted directly over Table Storage's server-native primitives:
//
//  1. Durability across a process restart: state seeded + settled by one runtime is read
//     back by a fresh runtime over the SAME account (a memory map could not survive it),
//     and a leaked hold is refunded by LoadReservations on Open.
//  2. ETag CAS: a stale write gets a 412 → ErrETagMismatch, and concurrent mutations
//     converge with no lost update.
//  3. Atomic reservation claim: concurrent LoadAndDelete on one reservation → exactly
//     one winner, every loser ErrReservationNotFound (no double-settle).

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"
	"github.com/3dl-dev/freerouter/metering/internal/ledger"
)

const (
	tblModel  = "test/model-1"
	tblVendor = "testvendor"
	tblSecret = "operator-secret"
)

func tblPrice() metering.Price { return metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0} }

func openTable(t *testing.T, dsn string) *metering.Runtime {
	t.Helper()
	rt, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendTableStorage, DSN: dsn})
	if err != nil {
		t.Fatalf("open table runtime: %v", err)
	}
	rt.SetPrice(tblModel, tblPrice())
	rt.SetOperatorCredential(tblVendor, tblSecret)
	return rt
}

// meterOnce drives one full reserve→settle over the meter and returns the settled usage.
func meterOnce(t *testing.T, rt *metering.Runtime, bearer string, inTok, outTok int) metering.SettledUsage {
	t.Helper()
	ctx := context.Background()
	tenant, err := rt.Meter.Resolve(ctx, bearer)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	est, err := rt.Meter.EstimateMicro(ctx, tenant, tblModel, inTok)
	if err != nil {
		t.Fatalf("estimate: %v", err)
	}
	res, err := rt.Meter.Reserve(ctx, tenant, est)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	settled, err := rt.Meter.Settle(ctx, res, metering.Usage{
		InputTokens:  inTok,
		OutputTokens: outTok,
		ModelID:      tblModel,
		Vendor:       tblVendor,
	})
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	return settled
}

func TestTableBackend_DurableAcrossRestart(t *testing.T) {
	dsn := requireAzurite(t)
	ctx := context.Background()

	root := "root-" + randToken()
	child := "child-" + randToken()
	bearer := randBearer()
	const initial = int64(5_000_000)

	// ---- process 1: seed the tenant tree + key + balance, meter a chat ----
	rt1 := openTable(t, dsn)
	if err := rt1.SeedBillingRoot(ctx, root, "sandbox", 0, initial); err != nil {
		t.Fatalf("seed billing root: %v", err)
	}
	if err := rt1.SeedChild(ctx, child, root); err != nil {
		t.Fatalf("seed child: %v", err)
	}
	if err := rt1.MintKey(ctx, bearer, child, root, metering.RoleTenant, 0, 0); err != nil {
		t.Fatalf("mint key: %v", err)
	}

	settled := meterOnce(t, rt1, bearer, 100, 50)
	genID := settled.GenerationID
	wantBalance := initial - settled.CostMicro
	if settled.CostMicro <= 0 {
		t.Fatalf("expected a positive settled cost, got %d", settled.CostMicro)
	}

	tenant1, err := rt1.Meter.Resolve(ctx, bearer)
	if err != nil {
		t.Fatalf("resolve pre-restart: %v", err)
	}
	bal1, err := rt1.Meter.Balance(ctx, tenant1)
	if err != nil {
		t.Fatalf("pre-restart balance: %v", err)
	}
	if bal1.BalanceMicro != wantBalance {
		t.Fatalf("pre-restart balance = %d, want %d", bal1.BalanceMicro, wantBalance)
	}
	if err := rt1.Close(); err != nil {
		t.Fatalf("close rt1: %v", err)
	}

	// ---- process 2: RESTART — a fresh runtime over the SAME account reads it all back ----
	rt2 := openTable(t, dsn)
	defer rt2.Close()

	// (1) tenant + minted key persisted: the same bearer resolves to the same account.
	tenant2, err := rt2.Meter.Resolve(ctx, bearer)
	if err != nil {
		t.Fatalf("resolve after restart: %v", err)
	}
	if tenant2.AccountID() != child || tenant2.ParentAccountID() != root {
		t.Fatalf("resolved tenant after restart = (%q, parent %q), want (%q, %q)",
			tenant2.AccountID(), tenant2.ParentAccountID(), child, root)
	}

	// (2) balance persisted at exactly the settled value, on the resolved terminus.
	bal2, err := rt2.Meter.Balance(ctx, tenant2)
	if err != nil {
		t.Fatalf("balance after restart: %v", err)
	}
	if bal2.BillingAccountID != root || bal2.BalanceMicro != wantBalance {
		t.Fatalf("balance after restart = %+v, want account %q at %d", bal2, root, wantBalance)
	}

	// (3) usage event persisted and reads back by generation id, attributed to the tenant.
	gen, err := rt2.Meter.Generation(ctx, tenant2, genID)
	if err != nil {
		t.Fatalf("generation after restart: %v", err)
	}
	if gen.AccountID != child || gen.InputTokens != 100 || gen.OutputTokens != 50 {
		t.Fatalf("generation after restart = %+v, want account %q tokens 100/50", gen, child)
	}
	if gen.CostUSD != settled.CostUSD {
		t.Fatalf("generation cost after restart = %v, want %v", gen.CostUSD, settled.CostUSD)
	}

	// (4) the reopened store is LIVE, not frozen: a settle-after-restart bills exactly,
	// drawing the persisted balance down by the new cost.
	settled2 := meterOnce(t, rt2, bearer, 200, 80)
	bal3, err := rt2.Meter.Balance(ctx, tenant2)
	if err != nil {
		t.Fatalf("post-restart balance: %v", err)
	}
	if bal3.BalanceMicro != wantBalance-settled2.CostMicro {
		t.Fatalf("balance after post-restart chat = %d, want %d", bal3.BalanceMicro, wantBalance-settled2.CostMicro)
	}
}

// TestTableBackend_ExpiredHoldRefundOnOpen proves crash recovery: a reservation left
// past its TTL (a hold leaked by a crashed pre-decrement) is refunded to the balance by
// LoadReservations when a fresh runtime Opens over the same account.
func TestTableBackend_ExpiredHoldRefundOnOpen(t *testing.T) {
	dsn := requireAzurite(t)
	ctx := context.Background()

	root := "leakroot-" + randToken()
	const initial = int64(5_000_000)
	const hold = int64(1_200_000)

	rt1 := openTable(t, dsn)
	if err := rt1.SeedBillingRoot(ctx, root, "sandbox", 0, initial); err != nil {
		t.Fatalf("seed billing root: %v", err)
	}

	// Simulate a pre-decrement whose owning process crashed before settle: decrement the
	// balance by `hold` under CAS, and Save a reservation for it dated past its TTL.
	rec, err := rt1.Balances.GetBalance(ctx, root)
	if err != nil {
		t.Fatalf("get balance: %v", err)
	}
	if _, err := rt1.Balances.DecrementBalance(ctx, root, hold, 0, rec.ETag); err != nil {
		t.Fatalf("decrement (simulated hold): %v", err)
	}
	leaked := ledger.BalanceReservation{
		ID:                 "leaked-" + randToken(),
		BillingAccountID:   root,
		EstimatedCostMicro: hold,
		CreatedAt:          time.Now().UTC().Add(-1 * time.Hour), // older than the 30m TTL
		TTL:                30 * time.Minute,
	}
	if err := rt1.Reservations.Save(ctx, leaked); err != nil {
		t.Fatalf("save leaked reservation: %v", err)
	}
	// The hold is currently withheld from the balance.
	if bal, _ := rt1.Balances.GetBalance(ctx, root); bal.BalanceMicro != initial-hold {
		t.Fatalf("pre-recovery balance = %d, want %d", bal.BalanceMicro, initial-hold)
	}
	if err := rt1.Close(); err != nil {
		t.Fatalf("close rt1: %v", err)
	}

	// RESTART: Open runs LoadReservations, which refunds the expired hold.
	rt2 := openTable(t, dsn)
	defer rt2.Close()

	bal, err := rt2.Balances.GetBalance(ctx, root)
	if err != nil {
		t.Fatalf("get balance after recovery: %v", err)
	}
	if bal.BalanceMicro != initial {
		t.Fatalf("balance after crash recovery = %d, want %d (hold refunded)", bal.BalanceMicro, initial)
	}
	// The reclaimed reservation is gone.
	if _, err := rt2.Reservations.Load(ctx, leaked.ID); !errors.Is(err, ledger.ErrReservationNotFound) {
		t.Fatalf("expired reservation should be claimed on recovery, got err=%v", err)
	}
}

// TestTableBackend_ETagCAS proves the ETag CAS contract over server ETags: a stale write
// is rejected with ErrETagMismatch (the 412 mapping), and concurrent credits converge
// with no lost update.
func TestTableBackend_ETagCAS(t *testing.T) {
	dsn := requireAzurite(t)
	ctx := context.Background()

	rt := openTable(t, dsn)
	defer rt.Close()

	acct := "cas-" + randToken()
	const initial = int64(1_000_000)
	if err := rt.SeedBillingRoot(ctx, acct, "sandbox", 0, initial); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Deterministic stale-write rejection: read etag E0, spend it once (→ E1), then a
	// second write under the now-stale E0 must 412 → ErrETagMismatch.
	rec, err := rt.Balances.GetBalance(ctx, acct)
	if err != nil {
		t.Fatalf("get balance: %v", err)
	}
	if _, err := rt.Balances.AddBalance(ctx, acct, 100, rec.ETag); err != nil {
		t.Fatalf("first add: %v", err)
	}
	if _, err := rt.Balances.AddBalance(ctx, acct, 100, rec.ETag); !errors.Is(err, ledger.ErrETagMismatch) {
		t.Fatalf("stale-etag write must be ErrETagMismatch, got %v", err)
	}

	// Convergence under contention: N concurrent credits, each retried at the test level
	// if the store's bounded CAS retry is exhausted, must all land — no lost update.
	baseline, err := rt.Balances.GetBalance(ctx, acct)
	if err != nil {
		t.Fatalf("baseline: %v", err)
	}
	const workers = 8
	const perWorker = int64(50_000)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				err := rt.Credit(ctx, acct, perWorker, "")
				if err == nil {
					return
				}
				// Credit exhausts its internal retries only under heavy contention; the
				// deposit did NOT land, so retry it — this asserts convergence, not a lost update.
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}
	wg.Wait()

	final, err := rt.Balances.GetBalance(ctx, acct)
	if err != nil {
		t.Fatalf("final balance: %v", err)
	}
	want := baseline.BalanceMicro + workers*perWorker
	if final.BalanceMicro != want {
		t.Fatalf("concurrent credits lost an update: balance = %d, want %d", final.BalanceMicro, want)
	}
}

// TestTableBackend_ReservationClaimRace proves the double-settle guard: many goroutines
// race LoadAndDelete on ONE reservation; exactly one wins and every loser gets
// ErrReservationNotFound, so a settle can never double-spend.
func TestTableBackend_ReservationClaimRace(t *testing.T) {
	dsn := requireAzurite(t)
	ctx := context.Background()

	rt := openTable(t, dsn)
	defer rt.Close()

	res := ledger.BalanceReservation{
		ID:                 "race-" + randToken(),
		BillingAccountID:   "acct-" + randToken(),
		EstimatedCostMicro: 777,
		CreatedAt:          time.Now().UTC(),
		TTL:                30 * time.Minute,
	}
	if err := rt.Reservations.Save(ctx, res); err != nil {
		t.Fatalf("save reservation: %v", err)
	}

	const claimers = 10
	var (
		wins     int
		notFound int
		other    []error
		mu       sync.Mutex
		wg       sync.WaitGroup
		start    = make(chan struct{})
	)
	for i := 0; i < claimers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got, err := rt.Reservations.LoadAndDelete(ctx, res.ID)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				wins++
				if got.ID != res.ID || got.EstimatedCostMicro != res.EstimatedCostMicro {
					other = append(other, errors.New("winner got wrong reservation payload"))
				}
			case errors.Is(err, ledger.ErrReservationNotFound):
				notFound++
			default:
				other = append(other, err)
			}
		}()
	}
	close(start)
	wg.Wait()

	if len(other) != 0 {
		t.Fatalf("unexpected claim errors: %v", other)
	}
	if wins != 1 {
		t.Fatalf("exactly one claimer must win, got %d wins (%d not-found)", wins, notFound)
	}
	if notFound != claimers-1 {
		t.Fatalf("every loser must get ErrReservationNotFound, got %d of %d", notFound, claimers-1)
	}
	// The reservation is fully claimed — a subsequent load finds nothing.
	if _, err := rt.Reservations.LoadAndDelete(ctx, res.ID); !errors.Is(err, ledger.ErrReservationNotFound) {
		t.Fatalf("post-race claim should be ErrReservationNotFound, got %v", err)
	}
}
