package fireworks

import (
	"context"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// TestOnboardedAdapterMetersIntoLinkedLedger is the end-to-end DoD proof for the onboarded
// Fireworks adapter: a REAL chat routed THROUGH the adapter meters into the tenant's in-repo
// metering ledger (nothing mocked at the meter boundary; only the vendor is the local wire
// server). The price is bridged FROM the adapter's own descriptor LIST PRICE. Drives the seam
// exactly as the router will: Resolve→EstimateMicro→Reserve→Credential→Chat→Settle.
func TestOnboardedAdapterMetersIntoLinkedLedger(t *testing.T) {
	const modelID = "meta-llama/llama-3.3-70b-instruct"

	var gotAuth string
	a := newAdapterFor(newVendorServer(t, &gotAuth))

	models, err := a.Models(context.Background())
	if err != nil {
		t.Fatalf("catalog: %v", err)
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
		t.Fatalf("model %q not in the curated catalog", modelID)
	}

	f := metertest.New(t)
	f.Runtime.SetOperatorCredential(Slug, metertest.OperatorSecret)
	f.Runtime.SetPrice(modelID, price)

	ctx := context.Background()
	startBal := f.TerminusBalanceMicro(t)
	if f.RecordedEventCount() != 0 {
		t.Fatalf("recorded events before chat = %d, want 0", f.RecordedEventCount())
	}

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

	resp, err := a.Chat(adapter.WithProviderCredential(ctx, cred.Secret), adapter.ChatRequest{
		Model:    egressLlama70B,
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("Reply with exactly the word: pong")}},
	})
	if err != nil {
		f.Meter.Release(ctx, res) //nolint:errcheck
		t.Fatalf("adapter chat: %v", err)
	}
	if resp.Usage == nil {
		t.Fatal("adapter returned no usage envelope to settle against")
	}

	settled, err := f.Meter.Settle(ctx, res, metering.Usage{
		InputTokens:  resp.Usage.PromptTokens,
		OutputTokens: resp.Usage.CompletionTokens,
		ModelID:      modelID,
		Vendor:       Slug,
	})
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}

	if gotAuth != "Bearer "+metertest.OperatorSecret {
		t.Errorf("vendor Authorization = %q, want operator bearer at egress", gotAuth)
	}
	wantMicro := int64(price.CostUSD(resp.Usage.PromptTokens, resp.Usage.CompletionTokens, 0, 0) * 1_000_000)
	if settled.CostMicro != wantMicro {
		t.Errorf("settled cost = %d micro, want %d (list-price formula over relayed tokens)", settled.CostMicro, wantMicro)
	}
	if settled.CostMicro <= 0 {
		t.Errorf("settled cost = %d, want > 0 (never bill 0 while billable)", settled.CostMicro)
	}
	if settled.IsBYOK {
		t.Error("settled is_byok = true, want false (operator-root custody)")
	}
	if got := f.TerminusBalanceMicro(t); got != startBal-settled.CostMicro {
		t.Errorf("terminus balance = %d, want %d (debited by settled cost)", got, startBal-settled.CostMicro)
	}
	if f.RecordedEventCount() != 1 {
		t.Fatalf("recorded events = %d, want 1", f.RecordedEventCount())
	}
	ev := f.Runtime.Recorder.Events()[0]
	if ev.AccountID != "dev-1" {
		t.Errorf("event account = %q, want dev-1", ev.AccountID)
	}
	if ev.InputTokens != resp.Usage.PromptTokens || ev.OutputTokens != resp.Usage.CompletionTokens {
		t.Errorf("recorded tokens = %d/%d, want %d/%d", ev.InputTokens, ev.OutputTokens, resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
	}
	gen := f.Generation(t, tenant, settled.GenerationID)
	if gen.CostUSD != settled.CostUSD {
		t.Errorf("Generation cost = %v, want settled %v", gen.CostUSD, settled.CostUSD)
	}
	t.Logf("metered fireworks chat: tokens=%d/%d cost=%dµUSD gen=%s",
		ev.InputTokens, ev.OutputTokens, settled.CostMicro, settled.GenerationID)
}
