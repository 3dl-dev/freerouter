package metertest_test

// KEYSTONE durability proof (freerouter-80f, the realness fix): freerouter's FULL
// self-serve flow — signup → top-up → a metered chat → usage/balance read — runs
// against a REAL SQLite file; then the gateway process is RESTARTED (the runtime is
// closed and a brand-new metering.Open is taken over the SAME file, exactly as a
// scaled-from-zero cold start would), and the tenant, its key, its balance, and its
// usage event are all read back correctly. A memory map cannot survive the reopen —
// this is what proves the storage is durable, not a phony in-process map.

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/provision"
)

func TestFullFlowDurableAcrossGatewayRestart(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "gateway.db")
	price := metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0}
	req := func() core.ChatCompletionRequest {
		return core.ChatCompletionRequest{
			Model:    metertest.DefaultModel,
			Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("hello durable metered world")}},
		}
	}

	// One mock provider upstream serves both process lifetimes.
	up := metertest.NewUpstream()
	defer up.Close()

	// ---- process 1: boot the gateway meter, sign up, top up, run a metered chat ----
	rt1, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendSQLite, DSN: dbPath})
	if err != nil {
		t.Fatalf("open rt1: %v", err)
	}
	// Operator config (prices + provider credential) is seeded at boot from config.
	rt1.SetPrice(metertest.DefaultModel, price)
	rt1.SetOperatorCredential(metertest.DefaultVendor, metertest.OperatorSecret)

	prov1 := provision.NewDev(rt1, rt1.Meter)
	signup, err := prov1.Signup(ctx, "Durable Co")
	if err != nil {
		t.Fatalf("signup: %v", err)
	}
	bearer := signup.Bearer
	wantAccount := signup.AccountID

	tenant1, err := rt1.Meter.Resolve(ctx, bearer)
	if err != nil {
		t.Fatalf("resolve after signup: %v", err)
	}
	if _, err := prov1.TopUp(ctx, tenant1, 5_000_000); err != nil {
		t.Fatalf("top-up: %v", err)
	}

	chat := metertest.DriveChat(t, rt1.Meter, up, metertest.DefaultVendor, bearer, req())
	genID := chat.Settled.GenerationID
	wantBalance := int64(5_000_000) - chat.Settled.CostMicro

	// Pre-restart sanity: the settled balance is what we expect.
	bal1, err := rt1.Meter.Balance(ctx, tenant1)
	if err != nil {
		t.Fatalf("pre-restart balance: %v", err)
	}
	if bal1.BalanceMicro != wantBalance {
		t.Fatalf("pre-restart balance = %d, want %d", bal1.BalanceMicro, wantBalance)
	}

	// Shut the gateway down. Everything now lives only in the SQLite file.
	if err := rt1.Close(); err != nil {
		t.Fatalf("close rt1: %v", err)
	}

	// ---- process 2: RESTART — a fresh runtime over the SAME file ----
	rt2, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendSQLite, DSN: dbPath})
	if err != nil {
		t.Fatalf("open rt2: %v", err)
	}
	defer rt2.Close()
	// Cold-start config re-seed (env/catalog), NOT tenant state.
	rt2.SetPrice(metertest.DefaultModel, price)
	rt2.SetOperatorCredential(metertest.DefaultVendor, metertest.OperatorSecret)

	// (1) The tenant + its minted key PERSISTED: the same bearer resolves to the same account.
	tenant2, err := rt2.Meter.Resolve(ctx, bearer)
	if err != nil {
		t.Fatalf("resolve after restart: %v", err)
	}
	if tenant2.AccountID() != wantAccount {
		t.Fatalf("resolved account after restart = %q, want %q", tenant2.AccountID(), wantAccount)
	}

	// (2) The balance PERSISTED at exactly the settled value.
	bal2, err := rt2.Meter.Balance(ctx, tenant2)
	if err != nil {
		t.Fatalf("balance after restart: %v", err)
	}
	if bal2.BillingAccountID != wantAccount || bal2.BalanceMicro != wantBalance {
		t.Fatalf("balance after restart = %+v, want account %q at %d", bal2, wantAccount, wantBalance)
	}

	// (3) The usage event PERSISTED and reads back by generation id, attributed to the tenant.
	gen, err := rt2.Meter.Generation(ctx, tenant2, genID)
	if err != nil {
		t.Fatalf("generation after restart: %v", err)
	}
	if gen.AccountID != wantAccount || gen.InputTokens != up.PromptTokens || gen.OutputTokens != up.CompletionTokens {
		t.Fatalf("generation after restart = %+v, want account %q tokens %d/%d", gen, wantAccount, up.PromptTokens, up.CompletionTokens)
	}
	if gen.CostUSD != chat.Settled.CostUSD {
		t.Fatalf("generation cost after restart = %v, want %v", gen.CostUSD, chat.Settled.CostUSD)
	}

	// (4) The reopened store is LIVE, not frozen: a fresh metered chat draws the persisted
	// balance down further, proving the restart resumed real durable state.
	chat2 := metertest.DriveChat(t, rt2.Meter, up, metertest.DefaultVendor, bearer, req())
	bal3, err := rt2.Meter.Balance(ctx, tenant2)
	if err != nil {
		t.Fatalf("post-restart chat balance: %v", err)
	}
	if bal3.BalanceMicro != wantBalance-chat2.Settled.CostMicro {
		t.Fatalf("balance after post-restart chat = %d, want %d", bal3.BalanceMicro, wantBalance-chat2.Settled.CostMicro)
	}
}
