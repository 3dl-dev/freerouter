package bedrock

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// TestBedrockMetersIntoLinkedLedger is the end-to-end metering proof (freerouter-dd5): a chat
// routed THROUGH the Bedrock adapter (fake Converse client, no AWS network) meters into the
// tenant's in-repo metering ledger, exactly as the router drives it:
//
//	Resolve(bearer) → EstimateMicro → Reserve → Credential(vendor) →
//	adapter.Chat(ctx+credential) → Settle(actual tokens).
//
// The NON-OBVIOUS point this proves (the sentinel credential, freerouter-fd1): Bedrock's real
// credential is the SDK client, not a bearer string — but the router still calls
// Meter.Credential(ctx, tenant, "bedrock") before egress and 502s without a registered
// credential. So the gateway registers a non-empty SENTINEL operator credential for "bedrock";
// because Auth.Scheme is "none" the adapter IGNORES the ctx credential entirely. The metered
// round-trip still Reserves→Settles→debits the ledger — un-bypassability comes from the
// reservation handle, NOT the credential string. Nothing is mocked at the meter boundary
// (metertest wraps the real in-repo meter over real SQLite); only the vendor is faked.
func TestBedrockMetersIntoLinkedLedger(t *testing.T) {
	const modelID = "anthropic/claude-opus-4-8"

	// The vendor: a fake Converse client returning a scripted completion with real token usage.
	fc := &fakeConverse{out: &bedrockruntime.ConverseOutput{
		StopReason: brtypes.StopReasonEndTurn,
		Usage:      &brtypes.TokenUsage{InputTokens: aws.Int32(37), OutputTokens: aws.Int32(21), TotalTokens: aws.Int32(58)},
		Metrics:    &brtypes.ConverseMetrics{},
		Output: &brtypes.ConverseOutputMemberMessage{Value: brtypes.Message{
			Role:    brtypes.ConversationRoleAssistant,
			Content: []brtypes.ContentBlock{&brtypes.ContentBlockMemberText{Value: "metered pong"}},
		}},
	}}
	a := newTestAdapter(fc, nil)

	// SINGLE SOURCE OF PRICE: price the meter FROM the adapter's own descriptor LIST PRICE via
	// the catalog bridge — the exact number GET /models displays — not a separate literal.
	models, err := a.Models(context.Background())
	if err != nil {
		t.Fatalf("Models: %v", err)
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
	// Register the SENTINEL operator credential for bedrock and price the meter from the
	// descriptor's list price. The sentinel satisfies Meter.Credential; its value is never
	// presented upstream (Auth.Scheme "none").
	f.Runtime.SetOperatorCredential(Slug, metertest.OperatorSecret)
	f.Runtime.SetPrice(modelID, price)

	ctx := context.Background()
	startBal := f.TerminusBalanceMicro(t)
	if f.RecordedEventCount() != 0 {
		t.Fatalf("recorded events before chat = %d, want 0", f.RecordedEventCount())
	}

	// ── Drive the seam lifecycle around the adapter, in the router's order. ──
	tenant, err := f.Meter.Resolve(ctx, metertest.DevKey)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	est, err := f.Meter.EstimateMicro(ctx, tenant, modelID, 40)
	if err != nil {
		t.Fatalf("EstimateMicro: %v", err)
	}
	res, err := f.Meter.Reserve(ctx, tenant, est)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	// Credential succeeds only because the sentinel was registered — this is the router's gate.
	cred, err := f.Meter.Credential(ctx, tenant, Slug)
	if err != nil {
		f.Meter.Release(ctx, res) //nolint:errcheck
		t.Fatalf("Credential (sentinel required): %v", err)
	}
	if cred.Secret != metertest.OperatorSecret || cred.IsBYOK {
		t.Fatalf("Credential = %+v, want sentinel operator secret, is_byok=false", cred)
	}

	// The chat THROUGH the adapter, with the seam credential injected at egress. Because the
	// scheme is "none" the adapter ignores cred.Secret — the fake SDK client is the credential.
	resp, err := a.Chat(adapter.WithProviderCredential(ctx, cred.Secret), adapter.ChatRequest{
		Model:    modelID,
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("Reply with exactly: metered pong")}},
	})
	if err != nil {
		f.Meter.Release(ctx, res) //nolint:errcheck
		t.Fatalf("adapter chat: %v", err)
	}
	if resp.Usage == nil {
		t.Fatal("adapter returned no usage envelope to settle against")
	}

	// Settle against the tokens the ADAPTER relayed (the fake's usage).
	settled, err := f.Meter.Settle(ctx, res, metering.Usage{
		InputTokens:  resp.Usage.PromptTokens,
		OutputTokens: resp.Usage.CompletionTokens,
		ModelID:      modelID,
		Vendor:       Slug,
	})
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}

	// ── Assertions: the metered chat debited the linked ledger by the settled cost. ──
	wantMicro := int64(price.CostUSD(resp.Usage.PromptTokens, resp.Usage.CompletionTokens, 0, 0) * 1_000_000)
	if settled.CostMicro != wantMicro {
		t.Errorf("settled cost = %d micro, want %d (list-price formula over relayed tokens)", settled.CostMicro, wantMicro)
	}
	if settled.IsBYOK {
		t.Error("settled is_byok = true, want false (operator-root custody)")
	}
	if got := f.TerminusBalanceMicro(t); got != startBal-settled.CostMicro {
		t.Errorf("terminus balance = %d, want %d (debited by settled cost)", got, startBal-settled.CostMicro)
	}
	// Exactly one usage event, attributed to the leaf, with the adapter's relayed token counts.
	if f.RecordedEventCount() != 1 {
		t.Fatalf("recorded events = %d, want exactly 1", f.RecordedEventCount())
	}
	ev := f.Runtime.Recorder.Events()[0]
	if ev.AccountID != "dev-1" {
		t.Errorf("event account = %q, want dev-1", ev.AccountID)
	}
	if ev.InputTokens != resp.Usage.PromptTokens || ev.OutputTokens != resp.Usage.CompletionTokens {
		t.Errorf("recorded tokens = %d/%d, want %d/%d (adapter's relayed usage)",
			ev.InputTokens, ev.OutputTokens, resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
	}
	if ev.InputTokens != 37 || ev.OutputTokens != 21 {
		t.Errorf("recorded tokens = %d/%d, want the fake's 37/21", ev.InputTokens, ev.OutputTokens)
	}
	// The just-recorded event reads back through the seam (linked store, not a local table).
	gen := f.Generation(t, tenant, settled.GenerationID)
	if gen.CostUSD != settled.CostUSD {
		t.Errorf("Generation cost = %v, want settled %v", gen.CostUSD, settled.CostUSD)
	}
	t.Logf("metered bedrock chat: tokens=%d/%d cost=%dµUSD is_byok=%v gen=%s",
		ev.InputTokens, ev.OutputTokens, settled.CostMicro, settled.IsBYOK, settled.GenerationID)
}
