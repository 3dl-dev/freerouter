package metering_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"
	"github.com/3dl-dev/freerouter/metering/internal/ledger"
	"github.com/3dl-dev/freerouter/metering/internal/tenant"
)

// TestSettleRefundsOverestimate — a reservation that over-covers (estimate prices
// input+equal output allowance) is refunded down to the actual cost at Settle.
func TestSettleRefundsOverestimate(t *testing.T) {
	ctx := context.Background()
	const startMicro = 5_000_000
	m, d := bootNestedMeter(t, startMicro)
	tenant, _ := m.Resolve(ctx, validKey)

	est, _ := m.EstimateMicro(ctx, tenant, "gpt-x", 1000) // prices 1000 in + 1000 out
	res, err := m.Reserve(ctx, tenant, est)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	// Actual usage is smaller than the estimate → overestimate.
	settled, err := m.Settle(ctx, res, metering.Usage{InputTokens: 1000, OutputTokens: 500, ModelID: "gpt-x", Vendor: "openai"})
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if est <= settled.CostMicro {
		t.Fatalf("estimate %d should exceed actual %d for this case", est, settled.CostMicro)
	}
	if bal := terminusBalance(t, ctx, d); bal != startMicro-settled.CostMicro {
		t.Fatalf("balance = %d, want %d (overestimate refunded)", bal, startMicro-settled.CostMicro)
	}
}

// TestSettleChargesUnderestimate — when the actual cost exceeds the pre-decremented
// estimate, Settle charges the additional difference so the balance reflects the true cost.
func TestSettleChargesUnderestimate(t *testing.T) {
	ctx := context.Background()
	const startMicro = 5_000_000
	m, d := bootNestedMeter(t, startMicro)
	tenant, _ := m.Resolve(ctx, validKey)

	est, _ := m.EstimateMicro(ctx, tenant, "gpt-x", 100) // small estimate: prices 100 in + 100 out
	res, err := m.Reserve(ctx, tenant, est)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	// Actual usage far exceeds the estimate → underestimate charge.
	settled, err := m.Settle(ctx, res, metering.Usage{InputTokens: 1000, OutputTokens: 500, ModelID: "gpt-x", Vendor: "openai"})
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if est >= settled.CostMicro {
		t.Fatalf("estimate %d should be below actual %d for this case", est, settled.CostMicro)
	}
	if bal := terminusBalance(t, ctx, d); bal != startMicro-settled.CostMicro {
		t.Fatalf("balance = %d, want %d (underestimate charged the true cost)", bal, startMicro-settled.CostMicro)
	}
}

// TestUnpriceableModelRefundsBothHolds — an unpriceable settle model refunds BOTH the
// budget and balance holds (nothing leaks), then fails with ErrNotFound.
func TestUnpriceableModelRefundsBothHolds(t *testing.T) {
	ctx := context.Background()
	const startMicro = 5_000_000
	m, d := bootNestedMeter(t, startMicro)
	tenant, _ := m.Resolve(ctx, validKey)
	est, _ := m.EstimateMicro(ctx, tenant, "gpt-x", 1000)
	res, err := m.Reserve(ctx, tenant, est)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	// Settle against a model with no registered price.
	if _, err := m.Settle(ctx, res, metering.Usage{InputTokens: 1000, OutputTokens: 500, ModelID: "unpriced", Vendor: "openai"}); !errors.Is(err, metering.ErrNotFound) {
		t.Fatalf("Settle err = %v, want ErrNotFound", err)
	}
	if bal := terminusBalance(t, ctx, d); bal != startMicro {
		t.Fatalf("balance = %d, want %d (both holds refunded, nothing leaked)", bal, startMicro)
	}
	if n := len(d.Recorder.Events()); n != 0 {
		t.Fatalf("recorded events = %d, want 0 (unpriceable settle records nothing)", n)
	}
}

// TestBYOOverOperatorPrecedenceUpTree — a BYO credential registered on an ANCESTOR
// wins over the operator-root secret for a descendant's request.
func TestBYOOverOperatorPrecedenceUpTree(t *testing.T) {
	ctx := context.Background()
	m, d := bootNestedMeter(t, 5_000_000)
	// Register a BYO key on team-a (the ancestor of dev-1).
	d.RegisterBYO("team-a", "openai", "sk-team-a-byo")

	tenant, _ := m.Resolve(ctx, validKey) // resolves dev-1
	cred, err := m.Credential(ctx, tenant, "openai")
	if err != nil {
		t.Fatalf("Credential: %v", err)
	}
	if !cred.IsBYOK || cred.Secret != "sk-team-a-byo" {
		t.Fatalf("Credential = %+v, want ancestor BYO (is_byok=true, sk-team-a-byo)", cred)
	}

	// A vendor with no BYO anywhere falls back to operator-root.
	fallback, err := m.Credential(ctx, tenant, "openai2")
	if !errors.Is(err, metering.ErrNoCredential) {
		// openai2 has neither BYO nor operator — expect ErrNoCredential.
		t.Fatalf("Credential(openai2) err = %v, want ErrNoCredential (got cred %+v)", err, fallback)
	}
}

// TestBYOVendorsListsNamesOnly — BYOVendors reports the vendor NAMES an account has a
// directly-registered BYO credential for, sorted; it never returns (nor is there any API to
// return) a stored BYO secret (C-19). It lists only the account's OWN registrations, not
// ancestor-inherited custody.
func TestBYOVendorsListsNamesOnly(t *testing.T) {
	_, d := bootNestedMeter(t, 5_000_000)

	// No registrations → empty.
	if got := d.BYOVendors("dev-1"); len(got) != 0 {
		t.Fatalf("BYOVendors(dev-1) = %v, want empty", got)
	}

	// Register two vendors on dev-1 and one on the ancestor team-a.
	d.RegisterBYO("dev-1", "openai", "sk-dev-openai")
	d.RegisterBYO("dev-1", "anthropic", "sk-dev-anthropic")
	d.RegisterBYO("team-a", "groq", "sk-team-groq")

	got := d.BYOVendors("dev-1")
	if len(got) != 2 || got[0] != "anthropic" || got[1] != "openai" {
		t.Fatalf("BYOVendors(dev-1) = %v, want sorted [anthropic openai] (own registrations only)", got)
	}
	// It reports names only — the returned slice can never carry a secret.
	for _, v := range got {
		if v == "sk-dev-openai" || v == "sk-dev-anthropic" {
			t.Fatalf("C-19 VIOLATION: BYOVendors returned a secret: %v", got)
		}
	}
	// The ancestor's own registration is listed under the ancestor, not the leaf.
	if got := d.BYOVendors("team-a"); len(got) != 1 || got[0] != "groq" {
		t.Fatalf("BYOVendors(team-a) = %v, want [groq]", got)
	}
}

// TestNoneProviderBypassesBalance — a billing terminus with the "none" provider
// bypasses balance enforcement: Reserve holds nothing and the balance never moves,
// even across Settle.
func TestNoneProviderBypassesBalance(t *testing.T) {
	ctx := context.Background()
	d := metering.NewInMemoryDev()
	const startMicro = 1_000_000
	if err := d.SeedBillingRoot(ctx, "free-root", "none", 0, startMicro); err != nil {
		t.Fatalf("seed root: %v", err)
	}
	if err := d.SeedChild(ctx, "free-child", "free-root"); err != nil {
		t.Fatalf("seed child: %v", err)
	}
	if err := d.MintKey(ctx, validKey, "free-child", "free-root", metering.RoleTenant, 0, 0); err != nil {
		t.Fatalf("mint key: %v", err)
	}
	d.SetPrice("gpt-x", metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0})
	d.SetOperatorCredential("openai", "sk-op")

	m := d.Meter
	tenant, _ := m.Resolve(ctx, validKey)
	est, _ := m.EstimateMicro(ctx, tenant, "gpt-x", 1000)
	res, err := m.Reserve(ctx, tenant, est)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	// Balance untouched by Reserve under "none".
	if rec, _ := d.Balances.GetBalance(ctx, "free-root"); rec.BalanceMicro != startMicro {
		t.Fatalf("balance after Reserve = %d, want %d (none-provider bypass)", rec.BalanceMicro, startMicro)
	}
	settled, err := m.Settle(ctx, res, metering.Usage{InputTokens: 1000, OutputTokens: 500, ModelID: "gpt-x", Vendor: "openai"})
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if settled.CostMicro <= 0 {
		t.Fatalf("settled cost = %d, want > 0 (still priced/recorded)", settled.CostMicro)
	}
	// Balance still untouched after Settle — enforcement bypassed but usage recorded.
	if rec, _ := d.Balances.GetBalance(ctx, "free-root"); rec.BalanceMicro != startMicro {
		t.Fatalf("balance after Settle = %d, want %d (none-provider bypass)", rec.BalanceMicro, startMicro)
	}
	if n := len(d.Recorder.Events()); n != 1 {
		t.Fatalf("recorded events = %d, want 1 (usage still metered under none)", n)
	}
}

// --- internal-ledger lifecycle tests (reconciler, double-settle, CAS) ---

func newLedgerFixture(t *testing.T, ttl time.Duration, startMicro int64) (context.Context, *ledger.BalanceLimiter, *ledger.MemoryBalanceStore) {
	t.Helper()
	ctx := context.Background()
	accounts := tenant.NewMemoryAccountStore()
	prov := "sandbox"
	floor := int64(0)
	if err := accounts.Create(ctx, tenant.AccountRecord{AccountID: "root", BillingProvider: &prov, SpendingFloor: &floor}); err != nil {
		t.Fatalf("create root: %v", err)
	}
	balances := ledger.NewMemoryBalanceStore()
	if err := balances.InitBalance(ctx, "root", startMicro); err != nil {
		t.Fatalf("init balance: %v", err)
	}
	var bl *ledger.BalanceLimiter
	if ttl > 0 {
		bl = ledger.NewBalanceLimiterWithTTL(balances, accounts, ttl)
	} else {
		bl = ledger.NewBalanceLimiterMemory(balances, accounts)
	}
	return ctx, bl, balances
}

// TestReconcilerRefundsExpiredHold — a reservation past its TTL is refunded by a
// single reconciler sweep, restoring the pre-decremented balance (crash-leak recovery).
func TestReconcilerRefundsExpiredHold(t *testing.T) {
	const startMicro = 1_000_000
	ctx, bl, balances := newLedgerFixture(t, time.Nanosecond, startMicro)

	resID, err := bl.PreDecrement(ctx, "root", 250_000)
	if err != nil {
		t.Fatalf("PreDecrement: %v", err)
	}
	if resID == "" {
		t.Fatal("expected a reservation id")
	}
	if rec, _ := balances.GetBalance(ctx, "root"); rec.BalanceMicro != startMicro-250_000 {
		t.Fatalf("balance after PreDecrement = %d, want %d", rec.BalanceMicro, startMicro-250_000)
	}

	rc := ledger.NewReconciler(bl, time.Minute)
	if n := rc.SweepOnce(ctx); n != 1 {
		t.Fatalf("reconciler refunded %d, want 1", n)
	}
	if rec, _ := balances.GetBalance(ctx, "root"); rec.BalanceMicro != startMicro {
		t.Fatalf("balance after sweep = %d, want %d (expired hold refunded)", rec.BalanceMicro, startMicro)
	}
	// A second sweep finds nothing (already claimed).
	if n := rc.SweepOnce(ctx); n != 0 {
		t.Fatalf("second sweep refunded %d, want 0", n)
	}
}

// TestLoadAndDeleteDoubleSettleGuard — a concurrent settle (Adjust) and reconcile
// (Refund) on the same reservation resolve to exactly one winner; the loser gets
// ErrReservationNotFound. This is the correctness heart of the money path.
func TestLoadAndDeleteDoubleSettleGuard(t *testing.T) {
	const startMicro = 1_000_000
	ctx, bl, _ := newLedgerFixture(t, 0, startMicro)

	resID, err := bl.PreDecrement(ctx, "root", 100_000)
	if err != nil {
		t.Fatalf("PreDecrement: %v", err)
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() { defer wg.Done(); errs[0] = bl.Adjust(ctx, resID, 40_000) }()
	go func() { defer wg.Done(); errs[1] = bl.Refund(ctx, resID) }()
	wg.Wait()

	winners, notFound := 0, 0
	for _, e := range errs {
		switch {
		case e == nil:
			winners++
		case errors.Is(e, ledger.ErrReservationNotFound):
			notFound++
		default:
			t.Fatalf("unexpected error: %v", e)
		}
	}
	if winners != 1 || notFound != 1 {
		t.Fatalf("winners=%d notFound=%d, want exactly one of each (no double-settle)", winners, notFound)
	}
}

// TestETagCASRetryUnderConcurrentMutation — concurrent credits against one billing
// account converge with no lost updates. The store's ETag CAS serializes the writers;
// each credit retries on a stale-ETag conflict until it commits. Deterministic: each
// goroutine loops until its credit succeeds, so the final balance is exact.
func TestETagCASRetryUnderConcurrentMutation(t *testing.T) {
	ctx := context.Background()
	d := metering.NewInMemoryDev()
	const startMicro = 1_000_000
	if err := d.SeedBillingRoot(ctx, "root", "sandbox", 0, startMicro); err != nil {
		t.Fatalf("seed root: %v", err)
	}

	const goroutines = 16
	const each = 1_000
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			for {
				if err := d.Credit(ctx, "root", each, ""); err == nil {
					return
				}
				// Retries exhausted under heavy contention — loop and try again so the
				// assertion stays deterministic while still exercising the CAS path.
			}
		}()
	}
	wg.Wait()

	rec, err := d.Balances.GetBalance(ctx, "root")
	if err != nil {
		t.Fatalf("GetBalance: %v", err)
	}
	want := int64(startMicro + goroutines*each)
	if rec.BalanceMicro != want {
		t.Fatalf("balance = %d, want %d (no lost updates under CAS)", rec.BalanceMicro, want)
	}
}

// TestDirectETagRejectsStaleWrite — a deterministic proof that a stale ETag is
// rejected: after one mutation the previously-read ETag no longer matches.
func TestDirectETagRejectsStaleWrite(t *testing.T) {
	ctx := context.Background()
	balances := ledger.NewMemoryBalanceStore()
	if err := balances.InitBalance(ctx, "acct", 1_000); err != nil {
		t.Fatalf("init: %v", err)
	}
	rec, _ := balances.GetBalance(ctx, "acct")
	stale := rec.ETag
	if _, err := balances.AddBalance(ctx, "acct", 500, stale); err != nil {
		t.Fatalf("first add: %v", err)
	}
	// The second write with the now-stale ETag must be rejected.
	if _, err := balances.AddBalance(ctx, "acct", 500, stale); !errors.Is(err, ledger.ErrETagMismatch) {
		t.Fatalf("stale write err = %v, want ErrETagMismatch", err)
	}
}
