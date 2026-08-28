package onboarding

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/adapter/generic"
	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// ProbeReport is the outcome of a LIVE conformance probe against a candidate descriptor's
// real base_url. It carries what the gate proved, so the onboarding service can relay a
// precise pass/fail to the provider.
type ProbeReport struct {
	ModelCount     int    // models returned by discovery (openai_list) or the inline list
	ProbeModel     string // the vendor model id the chat probe exercised
	ChatOK         bool   // a real chat round-trip returned an OpenAI-shaped completion
	StreamOK       bool   // a real SSE probe streamed at least one chunk to a stop (sse only)
	RelayedUsage   bool   // the completion carried a relayed usage envelope (token counts)
	NoMeteringLeak bool   // freerouter's relayed response carries no cost/is_byok
}

// Probe wraps a (previously VALIDATED) descriptor bundle in generic.Adapter pointed at its
// REAL base_url, injects the provider-submitted credential via the seam context EXACTLY as
// the router will (adapter.WithProviderCredential), and runs the live conformance:
//
//  1. Models(ctx) — real discovery (openai_list) or the inline list, normalized to oracle §1.3;
//  2. one real chat round-trip — asserts an OpenAI-shaped completion with a relayed usage
//     block and NO cost/is_byok in freerouter's relayed surface (the metering-leak guard);
//  3. if streaming=sse, one real stream probe — asserts at least one chunk to a stop.
//
// A non-nil error is the specific reason the descriptor is NOT cleared for go-live (bad
// auth, non-OpenAI response shape, discovery mismatch), returned to the provider for
// correction. Probe does NOT meter — that is SeamProof's job; the two together are Gate.
func Probe(ctx context.Context, o adapter.Onboarding, cred string, httpClient *http.Client) (ProbeReport, error) {
	var rep ProbeReport
	a := generic.FromOnboarding(o, httpClient)

	// The credential materializes only here, on the egress context, and rides out per the
	// descriptor's Auth scheme — the same path the router uses. A keyless tier passes "".
	pctx := ctx
	if cred != "" {
		pctx = adapter.WithProviderCredential(ctx, cred)
	}

	models, err := a.Models(pctx)
	if err != nil {
		return rep, fmt.Errorf("onboarding: probe discovery failed: %w", err)
	}
	if len(models) == 0 {
		return rep, fmt.Errorf("onboarding: probe discovery returned no models — nothing to route")
	}
	rep.ModelCount = len(models)
	rep.ProbeModel = probeModel(o.Provider.Slug, models[0].ID)

	// (2) A real non-streaming chat round-trip.
	resp, err := a.Chat(pctx, adapter.ChatRequest{
		Model:    rep.ProbeModel,
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("Reply with exactly the word: pong")}},
	})
	if err != nil {
		return rep, fmt.Errorf("onboarding: probe chat failed: %w", err)
	}
	if resp.Object != "chat.completion" {
		return rep, fmt.Errorf("onboarding: probe chat object=%q, want chat.completion (non-OpenAI response shape)", resp.Object)
	}
	if len(resp.Choices) == 0 || strings.TrimSpace(string(resp.Choices[0].Message.Content)) == "" {
		return rep, fmt.Errorf("onboarding: probe chat returned no assistant content")
	}
	rep.ChatOK = true
	if resp.Usage != nil {
		rep.RelayedUsage = true
	}
	// The metering-leak guard: freerouter's RELAYED response must carry no cost/is_byok —
	// those are the meter's to attach at egress, never the adapter's to surface.
	if leaked := meteringLeak(resp); leaked != "" {
		return rep, fmt.Errorf("onboarding: probe chat response leaks metering field %s — that is the meter's, not the adapter's", leaked)
	}
	rep.NoMeteringLeak = true

	// (3) A real stream probe when the descriptor declares SSE.
	if o.Provider.OpenAICompat.Streaming == "sse" {
		var chunks int
		var sawStop bool
		err := a.ChatStream(pctx, adapter.ChatRequest{
			Model:    rep.ProbeModel,
			Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("Say hello.")}},
		}, func(c adapter.ChatChunk) error {
			chunks++
			for _, ch := range c.Choices {
				if ch.FinishReason != nil && *ch.FinishReason == "stop" {
					sawStop = true
				}
			}
			return nil
		})
		if err != nil {
			return rep, fmt.Errorf("onboarding: probe stream failed: %w", err)
		}
		if chunks == 0 {
			return rep, fmt.Errorf("onboarding: probe stream produced no chunks (declared sse)")
		}
		if !sawStop {
			return rep, fmt.Errorf("onboarding: probe stream never reached a stop finish_reason")
		}
		rep.StreamOK = true
	}

	return rep, nil
}

// SeamReport is the outcome of the seam-metering proof: the settled usage the in-repo
// metering-library meter recorded for one metered round-trip through the candidate descriptor.
type SeamReport struct {
	Settled frmeter.SettledUsage // the seam's authoritative settled cost + is_byok
	Model   string               // the catalog model the round-trip metered against
}

// SeamProof drives ONE metered round-trip through the candidate descriptor and the given
// meter SEAM, proving egress rides the seam and lands in the linked ledger — the runtime
// analogue of the internal/metertest RunMeteredChat proof (design §2.3 step 3), but over
// the production frmeter.Meter interface so this package imports NO test code. The lifecycle
// is exactly the router's:
//
//	Resolve(bearer) → EstimateMicro → Reserve (pre-decrement the sub-wallet) →
//	Credential(vendor) (materialize the provider secret) → candidate.Chat (real HTTP,
//	credential injected on the egress ctx) → Settle (debit actual cost + record the event).
//
// Nothing is mocked at the meter boundary — meter is the in-repo metering library's real reserve→settle→record
// spine (the caller supplies it; in tests it is internal/metertest's linked SQLite meter).
// The candidate's base_url is a REAL HTTP endpoint. A non-nil error is a reason go-live is
// denied (unresolvable key, depleted wallet, unresolvable credential, provider error).
func SeamProof(ctx context.Context, meter frmeter.Meter, bearer, vendor, modelID string, o adapter.Onboarding, httpClient *http.Client) (SeamReport, error) {
	a := generic.FromOnboarding(o, httpClient)

	tenant, err := meter.Resolve(ctx, bearer)
	if err != nil {
		return SeamReport{}, fmt.Errorf("onboarding: seam proof resolve: %w", err)
	}
	req := adapter.ChatRequest{
		Model:    modelID,
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("Reply with exactly the word: pong")}},
	}
	est, err := meter.EstimateMicro(ctx, tenant, modelID, estimateInputTokens(req))
	if err != nil {
		return SeamReport{}, fmt.Errorf("onboarding: seam proof estimate: %w", err)
	}
	res, err := meter.Reserve(ctx, tenant, est)
	if err != nil {
		return SeamReport{}, fmt.Errorf("onboarding: seam proof reserve: %w", err)
	}
	cred, err := meter.Credential(ctx, tenant, vendor)
	if err != nil {
		_ = meter.Release(ctx, res)
		return SeamReport{}, fmt.Errorf("onboarding: seam proof credential: %w", err)
	}

	// Egress: the seam-resolved secret rides out on the candidate adapter's real HTTP call.
	ectx := adapter.WithProviderCredential(ctx, cred.Secret)
	resp, err := a.Chat(ectx, req)
	if err != nil {
		_ = meter.Release(ctx, res)
		return SeamReport{}, fmt.Errorf("onboarding: seam proof chat egress: %w", err)
	}
	if resp.Usage == nil {
		_ = meter.Release(ctx, res)
		return SeamReport{}, fmt.Errorf("onboarding: seam proof egress returned no usage envelope to settle against")
	}

	settled, err := meter.Settle(ctx, res, frmeter.Usage{
		InputTokens:  resp.Usage.PromptTokens,
		OutputTokens: resp.Usage.CompletionTokens,
		ModelID:      modelID,
		Vendor:       vendor,
	})
	if err != nil {
		return SeamReport{}, fmt.Errorf("onboarding: seam proof settle: %w", err)
	}
	return SeamReport{Settled: settled, Model: modelID}, nil
}

// Gate is the full go-live gate D and G invoke: structural Validate → live Probe → seam
// metering proof. It returns the reports and nil ONLY when all three pass; otherwise the
// first failure's specific reason. probeCred is the provider-submitted credential for the
// live probe; the seam proof resolves its OWN credential through meter.Credential (custody
// stays the seam's). bearer/vendor/modelID identify the provisioned probe tenant + the
// catalog model the metered round-trip settles against.
func Gate(ctx context.Context, meter frmeter.Meter, o adapter.Onboarding, probeCred, bearer, vendor, modelID string, httpClient *http.Client) (ProbeReport, SeamReport, error) {
	if err := Validate(o); err != nil {
		return ProbeReport{}, SeamReport{}, err
	}
	prep, err := Probe(ctx, o, probeCred, httpClient)
	if err != nil {
		return prep, SeamReport{}, err
	}
	srep, err := SeamProof(ctx, meter, bearer, vendor, modelID, o, httpClient)
	if err != nil {
		return prep, srep, err
	}
	return prep, srep, nil
}

// probeModel strips the author/slug prefix from a normalized catalog id to recover the
// vendor's own model id — what the vendor endpoint expects on the wire.
func probeModel(slug, catalogID string) string {
	return strings.TrimPrefix(catalogID, slug+"/")
}

// meteringLeak marshals freerouter's relayed response and returns the first metering field
// it finds (cost / is_byok), or "" when clean — the same guard generic_test's
// assertChatRoundTrip applies, proving the surface freerouter would relay carries no meter
// concept regardless of what the vendor put on the wire.
func meteringLeak(resp adapter.ChatResponse) string {
	raw, err := json.Marshal(resp)
	if err != nil {
		return ""
	}
	for _, f := range []string{`"cost"`, `"is_byok"`} {
		if strings.Contains(string(raw), f) {
			return strings.Trim(f, `"`)
		}
	}
	return ""
}

// estimateInputTokens is a trivial pre-call token estimate (word count) — it only sizes the
// reservation, which Settle refunds down to actual, so approximation is fine. This package
// computes no billed price; the meter does.
func estimateInputTokens(req adapter.ChatRequest) int {
	n := 0
	for _, m := range req.Messages {
		n += len(strings.Fields(string(m.Content)))
	}
	if n == 0 {
		n = 1
	}
	return n
}
