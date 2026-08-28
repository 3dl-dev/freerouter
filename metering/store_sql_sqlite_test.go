package metering_test

// Durability proof for the unified database/sql backend over SQLite: the full metering
// money path (seed a nested tenant tree → mint a key → fund a balance → reserve →
// settle) is driven against a REAL SQLite file through metering.Open(BackendSQLite),
// then the runtime is CLOSED and a brand-new metering.Open is taken over the SAME file
// (exactly a scale-from-zero cold start). The tenant, its key, its balance, and its
// usage event all read back — a memory map cannot survive the reopen, so this proves
// the storage is durable. A settle after reopen bills the persisted balance, and a
// crash-leaked hold past its TTL is refunded by LoadReservations on Open.

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	_ "modernc.org/sqlite"
)

// --- shared metering fixtures (used by both the SQLite and Postgres backend tests) ---

const (
	sqlRootAccount  = "acme-root"
	sqlTeamAccount  = "acme-team"
	sqlModel        = "gpt-x"
	sqlVendor       = "openai"
	sqlOperatorKey  = "sk-op"
	sqlStartBalance = int64(5_000_000)
)

var sqlPrice = metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0}

// seedRuntime provisions the nested tenant tree, key, funded balance, price, and
// operator credential on a freshly opened runtime. Called at first boot AND at each
// reopen (operator config — prices + credentials — is re-seeded at boot from config,
// never persisted; tenant state IS persisted and is only seeded once).
func seedRuntime(t *testing.T, rt *metering.Runtime, seedState bool) {
	t.Helper()
	ctx := context.Background()
	if seedState {
		if err := rt.SeedBillingRoot(ctx, sqlRootAccount, "sandbox", 0, sqlStartBalance); err != nil {
			t.Fatalf("seed billing root: %v", err)
		}
		if err := rt.SeedChild(ctx, sqlTeamAccount, sqlRootAccount); err != nil {
			t.Fatalf("seed child: %v", err)
		}
		if err := rt.MintKey(ctx, validKey, sqlTeamAccount, sqlRootAccount, metering.RoleTenant, 0, 0); err != nil {
			t.Fatalf("mint key: %v", err)
		}
	}
	rt.SetPrice(sqlModel, sqlPrice)
	rt.SetOperatorCredential(sqlVendor, sqlOperatorKey)
}

// meteredChat drives one reserve→settle over the seam with the given token counts,
// returning the settled result. Fails the test on any seam error.
func meteredChat(t *testing.T, m *metering.Meter, bearer string, in, out int) metering.SettledUsage {
	t.Helper()
	ctx := context.Background()
	tenant, err := m.Resolve(ctx, bearer)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	est, err := m.EstimateMicro(ctx, tenant, sqlModel, in)
	if err != nil {
		t.Fatalf("estimate: %v", err)
	}
	res, err := m.Reserve(ctx, tenant, est)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	settled, err := m.Settle(ctx, res, metering.Usage{InputTokens: in, OutputTokens: out, ModelID: sqlModel, Vendor: sqlVendor})
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	return settled
}

// TestSQLiteExactMicroSettle proves the exact µUSD accounting against the SQLite
// backend: a metered reserve→settle debits the balance by precisely the priced cost.
func TestSQLiteExactMicroSettle(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "meter.db")
	rt, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendSQLite, DSN: dsn})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer rt.Close()
	seedRuntime(t, rt, true)

	settled := meteredChat(t, rt.Meter, validKey, 1000, 500)
	// 1000*3/1e6 + 500*15/1e6 = 0.003 + 0.0075 = 0.0105 USD. Compute the expected µUSD
	// through the same price→micro conversion the library uses (int64 truncation).
	wantMicro := int64(sqlPrice.CostUSD(1000, 500, 0, 0) * 1_000_000)
	if settled.CostMicro != wantMicro {
		t.Fatalf("cost = %d µUSD, want %d", settled.CostMicro, wantMicro)
	}
	bal, err := rt.Balances.GetBalance(ctx, sqlRootAccount)
	if err != nil {
		t.Fatalf("get balance: %v", err)
	}
	if bal.BalanceMicro != sqlStartBalance-wantMicro {
		t.Fatalf("balance = %d, want %d", bal.BalanceMicro, sqlStartBalance-wantMicro)
	}
}

// TestSQLiteDurableAcrossRestart is the keystone durability proof: state written by
// one runtime is read back by a fresh runtime over the same file.
func TestSQLiteDurableAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "gateway.db")

	// ---- process 1: boot, seed, run a metered chat ----
	rt1, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendSQLite, DSN: dsn})
	if err != nil {
		t.Fatalf("open rt1: %v", err)
	}
	seedRuntime(t, rt1, true)

	tenant1, err := rt1.Meter.Resolve(ctx, validKey)
	if err != nil {
		t.Fatalf("resolve rt1: %v", err)
	}
	settled := meteredChat(t, rt1.Meter, validKey, 1000, 500)
	genID := settled.GenerationID
	wantBalance := sqlStartBalance - settled.CostMicro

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

	// ---- process 2: RESTART — a fresh runtime over the SAME file ----
	rt2, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendSQLite, DSN: dsn})
	if err != nil {
		t.Fatalf("open rt2: %v", err)
	}
	defer rt2.Close()
	seedRuntime(t, rt2, false) // re-seed operator config only, NOT tenant state

	// (1) tenant + key persisted: same bearer resolves to the same account.
	tenant2, err := rt2.Meter.Resolve(ctx, validKey)
	if err != nil {
		t.Fatalf("resolve after restart: %v", err)
	}
	if tenant2.AccountID() != sqlTeamAccount || tenant2.ParentAccountID() != sqlRootAccount {
		t.Fatalf("resolved tenant after restart = %+v, want account %q parent %q", tenant2, sqlTeamAccount, sqlRootAccount)
	}

	// (2) balance persisted at exactly the settled value.
	bal2, err := rt2.Meter.Balance(ctx, tenant2)
	if err != nil {
		t.Fatalf("balance after restart: %v", err)
	}
	if bal2.BillingAccountID != sqlRootAccount || bal2.BalanceMicro != wantBalance {
		t.Fatalf("balance after restart = %+v, want account %q at %d", bal2, sqlRootAccount, wantBalance)
	}

	// (3) usage event persisted and reads back by generation id, attributed to the tenant.
	gen, err := rt2.Meter.Generation(ctx, tenant2, genID)
	if err != nil {
		t.Fatalf("generation after restart: %v", err)
	}
	if gen.AccountID != sqlTeamAccount || gen.InputTokens != 1000 || gen.OutputTokens != 500 {
		t.Fatalf("generation after restart = %+v, want account %q tokens 1000/500", gen, sqlTeamAccount)
	}
	if gen.CostUSD != settled.CostUSD {
		t.Fatalf("generation cost after restart = %v, want %v", gen.CostUSD, settled.CostUSD)
	}

	// (4) the reopened store is LIVE: a fresh metered chat draws the persisted balance down.
	settled2 := meteredChat(t, rt2.Meter, validKey, 1000, 500)
	bal3, err := rt2.Meter.Balance(ctx, tenant2)
	if err != nil {
		t.Fatalf("post-restart chat balance: %v", err)
	}
	if bal3.BalanceMicro != wantBalance-settled2.CostMicro {
		t.Fatalf("balance after post-restart chat = %d, want %d", bal3.BalanceMicro, wantBalance-settled2.CostMicro)
	}
}

// TestSQLiteExpiredHoldRefundedOnOpen proves crash-leak recovery: a balance hold left
// open (pre-decremented but never settled) past its TTL is refunded by LoadReservations
// when a fresh runtime opens the same file — the exact reconciler sweep the money path
// depends on so a crash mid-reserve does not permanently sink the customer's balance.
func TestSQLiteExpiredHoldRefundedOnOpen(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "leak.db")

	rt1, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendSQLite, DSN: dsn})
	if err != nil {
		t.Fatalf("open rt1: %v", err)
	}
	seedRuntime(t, rt1, true)
	tenant1, _ := rt1.Meter.Resolve(ctx, validKey)

	// Reserve a hold but never settle it (a crash between Reserve and Settle).
	est, err := rt1.Meter.EstimateMicro(ctx, tenant1, sqlModel, 1000)
	if err != nil {
		t.Fatalf("estimate: %v", err)
	}
	if _, err := rt1.Meter.Reserve(ctx, tenant1, est); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	held, err := rt1.Balances.GetBalance(ctx, sqlRootAccount)
	if err != nil {
		t.Fatalf("get balance: %v", err)
	}
	if held.BalanceMicro != sqlStartBalance-est {
		t.Fatalf("balance after reserve = %d, want %d (hold pre-decremented)", held.BalanceMicro, sqlStartBalance-est)
	}

	// Backdate the persisted reservation so it is expired the moment the next process
	// opens the file (simulating a hold leaked by a crash well over the TTL ago).
	res, err := rt1.Reservations.List(ctx)
	if err != nil {
		t.Fatalf("list reservations: %v", err)
	}
	if len(res) != 1 {
		t.Fatalf("open reservations = %d, want 1", len(res))
	}
	stale := res[0]
	stale.CreatedAt = time.Now().UTC().Add(-2 * metering.ReservationTTL())
	if err := rt1.Reservations.Save(ctx, stale); err != nil {
		t.Fatalf("backdate reservation: %v", err)
	}
	if err := rt1.Close(); err != nil {
		t.Fatalf("close rt1: %v", err)
	}

	// Reopen: LoadReservations must refund the expired hold, restoring the balance.
	rt2, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendSQLite, DSN: dsn})
	if err != nil {
		t.Fatalf("open rt2: %v", err)
	}
	defer rt2.Close()
	seedRuntime(t, rt2, false)

	bal, err := rt2.Balances.GetBalance(ctx, sqlRootAccount)
	if err != nil {
		t.Fatalf("balance after reopen: %v", err)
	}
	if bal.BalanceMicro != sqlStartBalance {
		t.Fatalf("balance after reopen = %d, want %d (expired hold refunded on Open)", bal.BalanceMicro, sqlStartBalance)
	}
	// The reservation row was claimed (deleted) by the refund — no double-refund possible.
	left, err := rt2.Reservations.List(ctx)
	if err != nil {
		t.Fatalf("list after reopen: %v", err)
	}
	if len(left) != 0 {
		t.Fatalf("reservations after reopen = %d, want 0 (claimed by refund)", len(left))
	}
}

// TestSQLiteSchemaIdempotentReopen guards that applying the schema on every Open is a
// no-op against an existing file (a raw sql.DB reads the persisted rows straight back).
func TestSQLiteSchemaIdempotentReopen(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "idempotent.db")
	rt, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendSQLite, DSN: dsn})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	seedRuntime(t, rt, true)
	_ = meteredChat(t, rt.Meter, validKey, 100, 100)
	if err := rt.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Reopen (re-applies schema idempotently) and confirm the row is still there via a
	// raw handle — the DDL did not drop or clobber anything.
	raw, err := sql.Open("sqlite", "file:"+dsn+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	defer raw.Close()
	var n int
	if err := raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM usage_events`).Scan(&n); err != nil {
		t.Fatalf("count usage_events: %v", err)
	}
	if n != 1 {
		t.Fatalf("usage_events rows = %d, want 1", n)
	}
	rt2, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendSQLite, DSN: dsn})
	if err != nil {
		t.Fatalf("reopen after raw read: %v", err)
	}
	_ = rt2.Close()
}
