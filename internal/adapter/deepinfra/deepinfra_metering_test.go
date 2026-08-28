package deepinfra

import (
	"context"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// TestOnboardedAdapterMetersIntoLinkedLedger is the end-to-end DoD proof (freerouter-aa1):
// a REAL chat routed THROUGH the emitted DeepInfra adapter meters into the tenant's in-repo
// metering ledger. Nothing is mocked at the meter boundary — internal/metertest wraps the in-repo metering library's
// meter (reserve→settle→record over the real stores) and a provisioned nested tenant tree
// (op-root→team-a→dev-1); only the vendor is the local DeepInfra-wire server this package's
// conformance test already stands up. The adapter code stays a pure translator; it is the
// SEAM that meters, driven here exactly as the router (freerouter-ffa) will drive it:
//
//	Resolve(bearer) → EstimateMicro → Reserve → Credential(vendor) →
//	adapter.Chat(ctx+credential) → Settle(actual tokens).
//
// This proves the un-bypassable path for a NEWLY-ONBOARDED vendor: routing a chat through
// the DeepInfra adapter debits the nested sub-wallet and records an attributed usage event,
// and the operator secret materializes ONLY at egress (the vendor server sees the bearer).
// The adapter never touches metering; the ledger never lives in freerouter.
func TestOnboardedAdapterMetersIntoLinkedLedger(t *testing.T) {
	const modelID = "deepinfra/" + modelA

	// The vendor: this package's local DeepInfra-wire server (real loopback socket). gotAuth
	// captures the Authorization the adapter presented at egress.
	var gotAuth string
	a := newAdapterFor(newVendorServer(t, &gotAuth))

	// SINGLE SOURCE OF PRICE (freerouter-045): the meter is priced FROM the adapter's own
	// descriptor LIST PRICE via the catalog bridge — the exact number GET /models displays,
	// which for DeepInfra is the curated table (prices.go) — not a separate literal that
	// could diverge from what the marketplace shows. Slurp the catalog, take the model's
	// declared Pricing, bridge it to the meter's per-MTok rate.
	models, err := a.Models(context.Background())
	if err != nil {
		t.Fatalf("discover models: %v", err)
	}
	var price metering.Price
	var found bool
	for _, m := range models {
		if m.ID == modelID {
			price = catalog.ListPriceToMeterPrice(m.Pricing)
			found = true
		}
	}
	if !found {
		t.Fatalf("model %q not discovered from the DeepInfra-wire vendor", modelID)
	}
	if price.InputPerMTok <= 0 || price.OutputPerMTok <= 0 {
		t.Fatalf("bridged price = %+v, want non-zero (never Free-but-charged)", price)
	}

	f := metertest.New(t)
	// Register the operator credential for the newly-onboarded vendor and price the meter from
	// the descriptor's declared list price (the bridge above). This is the entire "add a vendor"
	// surface on the meter's side — DATA, no per-vendor meter code (contract C-12).
	f.Runtime.SetOperatorCredential(Slug, metertest.OperatorSecret)
	f.Runtime.SetPrice(modelID, price)

	ctx := context.Background()
	startBal := f.TerminusBalanceMicro(t)
	if f.RecordedEventCount() != 0 {
		t.Fatalf("recorded events before chat = %d, want 0", f.RecordedEventCount())
	}

	// ── Drive the seam lifecycle around the emitted adapter, in the router's order. ──
	tenant, err := f.Meter.Resolve(ctx, metertest.DevKey)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	est, err := f.Meter.EstimateMicro(ctx, tenant, modelID, 16)
	if err != nil {
		t.Fatalf("EstimateMicro: %v", err)
	}
	res, err := f.Meter.Reserve(ctx, tenant, est)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	cred, err := f.Meter.Credential(ctx, tenant, Slug)
	if err != nil {
		f.Meter.Release(ctx, res) //nolint:errcheck
		t.Fatalf("Credential: %v", err)
	}
	if cred.Secret != metertest.OperatorSecret || cred.IsBYOK {
		t.Fatalf("Credential = %+v, want operator secret, is_byok=false", cred)
	}

	// The real chat, THROUGH the emitted adapter, with the seam credential injected at egress.
	resp, err := a.Chat(adapter.WithProviderCredential(ctx, cred.Secret), adapter.ChatRequest{
		Model:    modelA,
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("Reply with exactly the word: pong")}},
	})
	if err != nil {
		f.Meter.Release(ctx, res) //nolint:errcheck
		t.Fatalf("adapter chat: %v", err)
	}
	if resp.Usage == nil {
		t.Fatal("adapter returned no usage envelope to settle against")
	}

	// Settle against the tokens the ADAPTER relayed (not invented numbers). prompt_tokens is
	// relayed WHOLE (v1 cache-inclusive decision) — the details.cached_tokens breakdown never
	// touches cost.
	settled, err := f.Meter.Settle(ctx, res, metering.Usage{
		InputTokens:  resp.Usage.PromptTokens,
		OutputTokens: resp.Usage.CompletionTokens,
		ModelID:      modelID,
		Vendor:       Slug,
	})
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}

	// ── Assertions: the chat metered into the linked ledger. ──

	// 1. The operator secret materialized ONLY at egress — the vendor server saw the bearer.
	if gotAuth != "Bearer "+metertest.OperatorSecret {
		t.Errorf("vendor Authorization = %q, want operator bearer at egress", gotAuth)
	}
	// 2. Cost is real (priced off the registered list price) and matches the price formula.
	wantMicro := int64(price.CostUSD(resp.Usage.PromptTokens, resp.Usage.CompletionTokens, 0, 0) * 1_000_000)
	if settled.CostMicro != wantMicro {
		t.Errorf("settled cost = %d micro, want %d (list-price formula over relayed tokens)", settled.CostMicro, wantMicro)
	}
	if settled.IsBYOK {
		t.Error("settled is_byok = true, want false (operator-root custody)")
	}
	// 3. The nested sub-wallet was debited by exactly the settled cost.
	if got := f.TerminusBalanceMicro(t); got != startBal-settled.CostMicro {
		t.Errorf("terminus balance = %d, want %d (debited by settled cost)", got, startBal-settled.CostMicro)
	}
	// 4. Exactly one usage event was recorded, attributed to the leaf, with the adapter's
	//    relayed token counts — proving the metered event came from the real round-trip.
	if f.RecordedEventCount() != 1 {
		t.Fatalf("recorded events = %d, want 1", f.RecordedEventCount())
	}
	ev := f.Runtime.Recorder.Events()[0]
	if ev.AccountID != "dev-1" {
		t.Errorf("event account = %q, want dev-1", ev.AccountID)
	}
	if ev.InputTokens != resp.Usage.PromptTokens || ev.OutputTokens != resp.Usage.CompletionTokens {
		t.Errorf("recorded tokens = %d/%d, want %d/%d (adapter's relayed usage)",
			ev.InputTokens, ev.OutputTokens, resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
	}
	// 5. The just-recorded event reads back through the seam (linked store, not a local table).
	gen := f.Generation(t, tenant, settled.GenerationID)
	if gen.CostUSD != settled.CostUSD {
		t.Errorf("Generation cost = %v, want settled %v", gen.CostUSD, settled.CostUSD)
	}
	t.Logf("metered deepinfra chat: tokens=%d/%d cost=%dµUSD is_byok=%v gen=%s",
		ev.InputTokens, ev.OutputTokens, settled.CostMicro, settled.IsBYOK, settled.GenerationID)
}
