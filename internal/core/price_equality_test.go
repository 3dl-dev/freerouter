package core_test

// GROUND SOURCE (real HTTP, real linked meter) for freerouter-045: the price the marketplace
// DISPLAYS at GET /api/v1/models MUST equal the price the meter BILLS for a routed+settled chat.
// ONE source of price — the adapter's descriptor LIST PRICE — flows to BOTH surfaces via the
// single catalog bridge (catalog.ListPriceToMeterPrice → the meter's price). There is no separate
// SetPrice override that could make a model read "Free" while it is charged a real rate.
//
// It drives the REAL core handler (metered routing.go + GET /models) over real HTTP against the
// in-repo meter (metertest — nothing mocked at the meter boundary; only the vendor upstream
// is a local stand-in). Coverage is the two cases the item names:
//
//   - groq/llama-3.3-70b-versatile — the vendor whose descriptor previously stamped "0" (shown as
//     "Free") while a hardcoded meter price billed the real rate. The equality proof would have
//     FAILED before this fix; it now holds because the descriptor carries the real list price and
//     the meter is priced from it. The test also asserts the displayed price is non-zero, so a
//     regression back to "Free" is caught.
//   - a runtime-onboarded vendor — the generic descriptor-driven adapter (exactly what a vendor
//     onboarded at runtime becomes), priced from its descriptor through the same one bridge.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/adapter/generic"
	"github.com/3dl-dev/freerouter/internal/adapter/groq"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// modelsListResponse mirrors the GET /models envelope (oracle §1.3): the displayed catalog,
// each model carrying its LIST PRICE — the number this test asserts the meter bills against.
type modelsListResponse struct {
	Data []adapter.Model `json:"data"`
}

// meteredChat is the settled /chat/completions envelope: relayed token counts + the meter's
// authoritative settled cost. cost is what the invariant compares against the displayed price.
type meteredChat struct {
	ID    string `json:"id"`
	Usage struct {
		PromptTokens     int     `json:"prompt_tokens"`
		CompletionTokens int     `json:"completion_tokens"`
		Cost             float64 `json:"cost"`
	} `json:"usage"`
}

// TestDisplayedPriceEqualsBilledPrice is the freerouter-045 DoD: for a routed+settled chat, the
// per-token price GET /api/v1/models DISPLAYS equals the per-token basis the meter BILLS —
// proven for groq (previously "Free") and a runtime-onboarded vendor, over the real metered core.
func TestDisplayedPriceEqualsBilledPrice(t *testing.T) {
	ctx := context.Background()

	// (1) The two vendors, each a local upstream. groqVendor speaks Groq's wire (OpenAI-list
	// /models discovery + /chat); the onboarded vendor is metertest's generic OpenAI upstream.
	groqVendor := newGroqWireVendor(t)
	onbUpstream := metertest.NewUpstream() // 1000 prompt / 500 completion tokens, deterministic
	defer onbUpstream.Close()

	const (
		groqModelID = "groq/llama-3.3-70b-versatile"
		onbSlug     = "onboarded"
		onbModelID  = "onboarded/echo-1"
	)

	// (2) Build ONE catalog with both vendors. groq is the real adapter (its descriptor now
	// carries the real list price); the onboarded vendor is the generic descriptor-driven adapter
	// with an inline descriptor + declared list price — exactly a runtime-onboarded vendor.
	groqAdapter := groq.New()
	groqAdapter.BaseURL = groqVendor.URL

	onb := adapter.Onboarding{
		Provider: adapter.ProviderDescriptor{
			Slug:        onbSlug,
			DisplayName: "Onboarded Vendor",
			BaseURL:     onbUpstream.URL(),
			Auth:        adapter.Auth{Scheme: "bearer", CredentialSource: "operator", KeyEnv: "ONBOARDED_KEY"},
			OpenAICompat: adapter.OpenAICompat{
				ChatCompletionsPath: "/chat/completions",
				Discovery:           "static",
				Streaming:           "sse",
			},
			DataPolicy: adapter.DataPolicy{Retention: "unknown"},
		},
		Models: []adapter.Model{{
			ID:            onbModelID,
			CanonicalSlug: onbModelID,
			Name:          "Echo 1",
			ContextLength: 8192,
			Architecture:  adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
			// Declared list price: $3/MTok in, $9/MTok out → per-token USD strings (oracle §1.3).
			Pricing: adapter.Pricing{Prompt: "0.000003", Completion: "0.000009"},
		}},
	}

	cat := catalog.New()
	if err := cat.Register(ctx, groqAdapter); err != nil {
		t.Fatalf("register groq adapter: %v", err)
	}
	if err := cat.Register(ctx, generic.FromOnboarding(onb, nil)); err != nil {
		t.Fatalf("register onboarded vendor: %v", err)
	}

	// (3) The linked meter + a funded nested tenant (op-root→team-a→dev-1, $5 prepaid). Price the
	// meter FROM the catalog descriptor via the SINGLE bridge for EVERY model — the same wiring
	// gateway.Build uses — and register each vendor's operator credential. No separate per-model
	// SetPrice override exists: the displayed list price is the only price.
	f := metertest.New(t)
	for _, m := range cat.Models() {
		f.Runtime.SetPrice(m.ID, catalog.ListPriceToMeterPrice(m.Pricing))
	}
	f.Runtime.SetOperatorCredential(groq.Slug, metertest.OperatorSecret)
	f.Runtime.SetOperatorCredential(onbSlug, metertest.OperatorSecret)

	// (4) The REAL metered core handler over the linked meter + this catalog.
	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: f.Meter, Catalog: cat}))
	defer srv.Close()
	client := srv.Client()

	// The displayed catalog, read ONCE — the exact prices a marketplace client sees.
	displayed := getModels(t, client, srv.URL)

	// Assert displayed price == billed price basis for each model.
	assertDisplayedEqualsBilled(t, client, srv.URL, displayed, groqModelID, true /* previouslyFree: must now be non-zero */)
	assertDisplayedEqualsBilled(t, client, srv.URL, displayed, onbModelID, false)
}

// assertDisplayedEqualsBilled routes+settles one chat for modelID, then asserts the meter's
// settled cost equals the per-token price GET /models DISPLAYED, applied to the relayed tokens.
func assertDisplayedEqualsBilled(t *testing.T, client *http.Client, baseURL string, displayed map[string]adapter.Pricing, modelID string, requireNonZero bool) {
	t.Helper()

	price, ok := displayed[modelID]
	if !ok {
		t.Fatalf("model %q absent from GET /models", modelID)
	}
	promptPerTok := mustParse(t, price.Prompt)
	completionPerTok := mustParse(t, price.Completion)

	if requireNonZero && (promptPerTok == 0 || completionPerTok == 0) {
		t.Fatalf("displayed price for %q is zero (prompt=%q completion=%q) — the 'Free'-but-charged divergence is back",
			modelID, price.Prompt, price.Completion)
	}

	var chat meteredChat
	doPost(t, client, baseURL+"/api/v1/chat/completions", metertest.DevKey,
		core.ChatCompletionRequest{
			Model:    modelID,
			Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("price parity check")}},
		}, &chat)

	if chat.Usage.PromptTokens == 0 || chat.Usage.CompletionTokens == 0 {
		t.Fatalf("%s: relayed tokens = %d/%d, want non-zero (chat did not route)", modelID, chat.Usage.PromptTokens, chat.Usage.CompletionTokens)
	}

	// The invariant: billed cost == DISPLAYED per-token price × relayed tokens.
	wantCost := float64(chat.Usage.PromptTokens)*promptPerTok + float64(chat.Usage.CompletionTokens)*completionPerTok
	if diff := chat.Usage.Cost - wantCost; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("%s: BILLED cost %v != DISPLAYED price basis %v (prompt %d×%v + completion %d×%v) — display and billing diverge",
			modelID, chat.Usage.Cost, wantCost, chat.Usage.PromptTokens, promptPerTok, chat.Usage.CompletionTokens, completionPerTok)
	}
	t.Logf("%s: displayed==billed cost=%v (prompt %d×%v + completion %d×%v)",
		modelID, chat.Usage.Cost, chat.Usage.PromptTokens, promptPerTok, chat.Usage.CompletionTokens, completionPerTok)
}

// getModels reads GET /api/v1/models and indexes each model's displayed Pricing by id.
func getModels(t *testing.T, client *http.Client, baseURL string) map[string]adapter.Pricing {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v1/models", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /models: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /models -> %d", resp.StatusCode)
	}
	var out modelsListResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode /models: %v", err)
	}
	m := make(map[string]adapter.Pricing, len(out.Data))
	for _, mm := range out.Data {
		m[mm.ID] = mm.Pricing
	}
	return m
}

// doPost performs one authenticated JSON POST and decodes the response, asserting HTTP 200.
func doPost(t *testing.T, client *http.Client, url, bearer string, body, out any) {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST %s -> %d", url, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatalf("decode POST %s: %v", url, err)
	}
}

func mustParse(t *testing.T, s string) float64 {
	t.Helper()
	if s == "" {
		return 0
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		t.Fatalf("parse price %q: %v", s, err)
	}
	return v
}

// newGroqWireVendor stands up a local server speaking Groq's wire: OpenAI-list /models discovery
// (so the real groq adapter discovers groq/llama-3.3-70b-versatile and stamps its descriptor list
// price) and a /chat/completions returning a deterministic usage block the meter settles against.
func newGroqWireVendor(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/models", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[` +
			`{"id":"llama-3.3-70b-versatile","object":"model","created":1733447754,"owned_by":"Meta",` +
			`"active":true,"context_window":131072,"max_completion_tokens":32768}]}`))
	})
	mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-groq","object":"chat.completion","created":1782826230,` +
			`"model":"llama-3.3-70b-versatile","choices":[{"index":0,"message":{"role":"assistant","content":"pong"},` +
			`"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":500,"total_tokens":1500}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}
