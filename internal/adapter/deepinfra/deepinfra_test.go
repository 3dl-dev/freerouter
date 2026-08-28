package deepinfra

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// GROUND SOURCE (always-on, deterministic): the emitted DeepInfra adapter is exercised over
// a REAL OpenAI-compatible HTTP server on a real loopback socket — real request/JSON/SSE/
// discovery wire, nothing stubbed in-process at the HTTP boundary. The server faithfully
// emulates DeepInfra's wire (its OpenAI-list /models discovery — prices absent, as DeepInfra
// returns them — its /chat/completions path + SSE), so the adapter's real translation/
// normalization code runs end to end. Because DeepInfra is BEARER-keyed, the server also
// asserts the adapter injected the seam-resolved bearer at egress (proving credential
// custody rides the seam, not a hardcoded key). The REAL EXTERNAL DeepInfra round-trip lives
// in deepinfra_live_test.go behind `-tags livevendor` (a flaky/keyed third party must not
// gate CI — CLAUDE.md rule 8).

const testBearer = "di-test-operator-secret"

// modelA / modelB are two DeepInfra ids the local wire server advertises. modelA is a
// curated-priced popular model; both must normalize with non-zero USD-string pricing.
const (
	modelA = "meta-llama/Meta-Llama-3.1-8B-Instruct"
	modelB = "deepseek-ai/DeepSeek-V3"
)

// newVendorServer stands up a real HTTP server speaking DeepInfra's wire. It records the
// last Authorization header so tests can prove the bearer rode out at egress.
func newVendorServer(t *testing.T, gotAuth *string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()

	// DeepInfra discovery: the standard OpenAI "list" envelope. DeepInfra returns the OpenAI
	// base fields only (id/object/created/owned_by) with NO prices and NO context window —
	// the adapter must NORMALIZE to oracle §1.3, supplying the fallback context and the
	// curated LIST PRICE.
	mux.HandleFunc("/v1/openai/models", func(w http.ResponseWriter, r *http.Request) {
		if gotAuth != nil {
			*gotAuth = r.Header.Get("Authorization")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[` +
			`{"id":"` + modelA + `","object":"model","created":1733447754,"owned_by":"meta-llama"},` +
			`{"id":"` + modelB + `","object":"model","created":1733447755,"owned_by":"deepseek-ai"}]}`))
	})

	// DeepInfra chat endpoint (standard OpenAI /chat/completions beneath /v1/openai).
	mux.HandleFunc("/v1/openai/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if gotAuth != nil {
			*gotAuth = r.Header.Get("Authorization")
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		stream, _ := body["stream"].(bool)
		if stream {
			writeSSE(t, w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// A cache-inclusive prompt_tokens with a prompt_tokens_details.cached_tokens breakdown
		// — DeepInfra's shape. The adapter relays prompt_tokens whole (v1 decision) and never
		// prices; the details block is ignored by the adapter's Usage envelope, proving no
		// metering leaks in.
		_, _ = w.Write([]byte(`{"id":"chatcmpl-di-1","object":"chat.completion","created":1782826230,` +
			`"model":"` + modelA + `","choices":[{"index":0,"message":{"role":"assistant","content":"pong"},` +
			`"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18,` +
			`"prompt_tokens_details":{"cached_tokens":4}}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// writeSSE emits a real OpenAI chat.completion.chunk SSE stream, flushing per event.
func writeSSE(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	fl, ok := w.(http.Flusher)
	if !ok {
		t.Fatal("test server response is not flushable")
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	frames := []string{
		`{"id":"chatcmpl-di-2","object":"chat.completion.chunk","created":1782826230,"model":"` + modelA + `","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`,
		`{"id":"chatcmpl-di-2","object":"chat.completion.chunk","created":1782826230,"model":"` + modelA + `","choices":[{"index":0,"delta":{"content":"Hello"}}]}`,
		`{"id":"chatcmpl-di-2","object":"chat.completion.chunk","created":1782826230,"model":"` + modelA + `","choices":[{"index":0,"delta":{"content":" there."}}]}`,
		`{"id":"chatcmpl-di-2","object":"chat.completion.chunk","created":1782826230,"model":"` + modelA + `","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	}
	for _, f := range frames {
		_, _ = w.Write([]byte("data: " + f + "\n\n"))
		fl.Flush()
	}
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
	fl.Flush()
}

// newAdapterFor points the adapter at the local wire server's /v1/openai root, mirroring
// DeepInfra's real base_url layout (chat/models live beneath /v1/openai).
func newAdapterFor(srv *httptest.Server) *Adapter {
	a := New()
	a.BaseURL = srv.URL + "/v1/openai"
	return a
}

// credCtx injects a seam-resolved bearer into the egress context exactly as the router does
// immediately before calling the adapter (internal/adapter/credential.go).
func credCtx(t *testing.T) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	return adapter.WithProviderCredential(ctx, testBearer), cancel
}

// TestGroundSource_ChatRoundTrip: the emitted adapter performs a real chat round-trip over a
// real HTTP socket, injecting the seam bearer at egress, and returns an OpenAI-compatible
// response. Proves the adapter meters NOTHING — it relays token counts and injects no cost.
func TestGroundSource_ChatRoundTrip(t *testing.T) {
	var gotAuth string
	a := newAdapterFor(newVendorServer(t, &gotAuth))
	ctx, cancel := credCtx(t)
	defer cancel()

	resp, err := a.Chat(ctx, adapter.ChatRequest{
		Model:    modelA,
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("Reply with exactly the word: pong")}},
	})
	if err != nil {
		t.Fatalf("chat round-trip failed: %v", err)
	}
	// The seam bearer rode out at egress (custody materializes only at the provider call).
	if gotAuth != "Bearer "+testBearer {
		t.Errorf("vendor Authorization = %q, want %q (seam credential at egress)", gotAuth, "Bearer "+testBearer)
	}
	if resp.Object != "chat.completion" {
		t.Errorf("object = %q, want chat.completion", resp.Object)
	}
	if resp.Model == "" {
		t.Error("response.model is empty")
	}
	if len(resp.Choices) == 0 || strings.TrimSpace(string(resp.Choices[0].Message.Content)) == "" {
		t.Fatalf("no assistant content returned: %+v", resp.Choices)
	}
	if resp.Choices[0].FinishReason != "stop" {
		t.Errorf("finish_reason = %q, want stop", resp.Choices[0].FinishReason)
	}
	// Relayed token envelope — prompt_tokens relayed WHOLE (v1 cache-inclusive decision), NO cost.
	if resp.Usage == nil || resp.Usage.PromptTokens != 11 || resp.Usage.CompletionTokens != 7 {
		t.Errorf("relayed usage wrong: %+v", resp.Usage)
	}
	raw, _ := json.Marshal(resp)
	for _, forbidden := range []string{`"cost"`, `"is_byok"`} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("adapter response contains %s — metering leaked into the adapter", forbidden)
		}
	}
	t.Logf("completion: model=%s content=%q finish=%s usage(in=%d out=%d)",
		resp.Model, string(resp.Choices[0].Message.Content), resp.Choices[0].FinishReason,
		resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
}

// TestGroundSource_ChatStream: the streaming round-trip yields OpenAI chat.completion.chunk
// events over a real SSE socket, flush-per-event, terminated by [DONE].
func TestGroundSource_ChatStream(t *testing.T) {
	a := newAdapterFor(newVendorServer(t, nil))
	ctx, cancel := credCtx(t)
	defer cancel()

	var chunks int
	var sawChunkObject, sawFinish bool
	var content strings.Builder
	err := a.ChatStream(ctx, adapter.ChatRequest{
		Model:    modelA,
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("Say hello.")}},
	}, func(c adapter.ChatChunk) error {
		chunks++
		if c.Object == "chat.completion.chunk" {
			sawChunkObject = true
		}
		for _, ch := range c.Choices {
			content.WriteString(ch.Delta.Content)
			if ch.FinishReason != nil && *ch.FinishReason == "stop" {
				sawFinish = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("streaming round-trip failed: %v", err)
	}
	if chunks == 0 || !sawChunkObject {
		t.Fatalf("expected chat.completion.chunk events, got chunks=%d objectSeen=%v", chunks, sawChunkObject)
	}
	if !sawFinish {
		t.Error("never saw a stop finish_reason")
	}
	if content.String() == "" {
		t.Error("assembled streamed content is empty")
	}
	t.Logf("streamed %d chunks; content=%q", chunks, content.String())
}

// TestGroundSource_ModelsMirrorOracleShape: Models() slurps the DeepInfra catalog over a
// real socket and normalizes the OpenAI-list shape (prices absent from the vendor) to the
// oracle GET /models model shape (§1.3), stamping the curated USD-string LIST PRICE and
// author/slug ids. The full catalog is pulled in one call.
func TestGroundSource_ModelsMirrorOracleShape(t *testing.T) {
	var gotAuth string
	a := newAdapterFor(newVendorServer(t, &gotAuth))
	ctx, cancel := credCtx(t)
	defer cancel()

	models, err := a.Models(ctx)
	if err != nil {
		t.Fatalf("model discovery failed: %v", err)
	}
	if gotAuth != "Bearer "+testBearer {
		t.Errorf("discovery Authorization = %q, want seam bearer", gotAuth)
	}
	// The full catalog is the 2 discovered CHAT models plus the curated embedding models
	// (embeddings.go), appended so the model→endpoint/price index routes + prices them.
	wantCount := 2 + len(embeddingModels())
	if len(models) != wantCount {
		t.Fatalf("slurped %d models, want %d (2 chat + %d curated embeddings): %+v", len(models), wantCount, len(embeddingModels()), models)
	}
	byID := map[string]adapter.Model{}
	for _, m := range models {
		byID[m.ID] = m
	}
	m, ok := byID["deepinfra/"+modelA]
	if !ok {
		t.Fatalf("normalized ids = %v, want deepinfra/%s present", keys(byID), modelA)
	}
	// The curated embedding models are present with a non-zero input list price (never "0").
	for _, em := range embeddingModels() {
		got, ok := byID[em.ID]
		if !ok {
			t.Fatalf("embedding model %q absent from the slurped catalog", em.ID)
		}
		if mustFloat(t, got.Pricing.Prompt) <= 0 {
			t.Errorf("embedding model %q has zero input list price while billable: %+v", em.ID, got.Pricing)
		}
	}
	if m.CanonicalSlug == "" {
		t.Errorf("model %q missing canonical_slug", m.ID)
	}
	if m.ContextLength <= 0 {
		t.Errorf("model %q context_length = %d, want > 0 (fallback supplied)", m.ID, m.ContextLength)
	}
	if len(m.Architecture.InputModalities) == 0 || len(m.Architecture.OutputModalities) == 0 {
		t.Errorf("model %q missing architecture modalities", m.ID)
	}
	// Curated pricing is present and non-zero (the "never Free-but-charged" invariant).
	assertUSDString(t, m.ID, "prompt", m.Pricing.Prompt, true)
	assertUSDString(t, m.ID, "completion", m.Pricing.Completion, true)
	if mustFloat(t, m.Pricing.Prompt) <= 0 || mustFloat(t, m.Pricing.Completion) <= 0 {
		t.Errorf("model %q has zero list price while billable: %+v", m.ID, m.Pricing)
	}
	assertOracleModelKeys(t, m)
	t.Logf("slurped %d model(s); %s prompt=%s completion=%s ctx=%d",
		len(models), m.ID, m.Pricing.Prompt, m.Pricing.Completion, m.ContextLength)
}

func keys(m map[string]adapter.Model) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func mustFloat(t *testing.T, s string) float64 {
	t.Helper()
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		t.Fatalf("price %q not numeric: %v", s, err)
	}
	return v
}

// assertOracleModelKeys verifies the serialized model carries the oracle §1.3 required keys
// so the OpenRouter-parity catalog consumes it unchanged.
func assertOracleModelKeys(t *testing.T, m adapter.Model) {
	t.Helper()
	raw, _ := json.Marshal(m)
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"id", "canonical_slug", "hugging_face_id", "name", "context_length",
		"architecture", "pricing", "top_provider", "per_request_limits",
	} {
		if _, ok := obj[key]; !ok {
			t.Errorf("model %q serialized shape missing oracle key %q", m.ID, key)
		}
	}
	var pricing map[string]json.RawMessage
	_ = json.Unmarshal(obj["pricing"], &pricing)
	for _, k := range []string{"prompt", "completion"} {
		if _, ok := pricing[k]; !ok {
			t.Errorf("model %q pricing missing %q", m.ID, k)
		}
	}
}

func assertUSDString(t *testing.T, modelID, dim, val string, required bool) {
	t.Helper()
	if val == "" {
		if required {
			t.Errorf("model %q pricing.%s is required but empty", modelID, dim)
		}
		return
	}
	if _, err := strconv.ParseFloat(val, 64); err != nil {
		t.Errorf("model %q pricing.%s = %q is not a numeric USD string", modelID, dim, val)
	}
}

// TestDescriptorMirrorsOracleSchema asserts the descriptor populates the oracle §4 "provider"
// object's required shape for a KEYED vendor: bearer scheme, a key_env REFERENCE (never a
// secret), the routable-minimum paths, and declared (present) field maps. Offline.
func TestDescriptorMirrorsOracleSchema(t *testing.T) {
	d := New().Descriptor()
	if d.Slug != Slug {
		t.Errorf("slug = %q, want %q", d.Slug, Slug)
	}
	if d.BaseURL == "" {
		t.Error("base_url is empty")
	}
	if !strings.HasSuffix(d.BaseURL, "/v1/openai") {
		t.Errorf("base_url = %q, want the /v1/openai-suffixed DeepInfra root", d.BaseURL)
	}
	if d.Auth.Scheme != "bearer" {
		t.Errorf("auth.scheme = %q, want bearer", d.Auth.Scheme)
	}
	if d.Auth.KeyEnv != KeyEnv {
		t.Errorf("auth.key_env = %q, want %q (reference to the operator key)", d.Auth.KeyEnv, KeyEnv)
	}
	if d.OpenAICompat.ChatCompletionsPath == "" {
		t.Error("openai_compat.chat_completions_path is empty (required for routability)")
	}
	if d.OpenAICompat.Streaming != "sse" {
		t.Errorf("openai_compat.streaming = %q, want sse", d.OpenAICompat.Streaming)
	}
	if d.OpenAICompat.FieldMap == nil || d.OpenAICompat.FinishReasonMap == nil {
		t.Error("field_map / finish_reason_map should be declared (present) even when empty")
	}
	// The descriptor carries a REFERENCE to the key, never the secret itself.
	raw, _ := json.Marshal(d)
	if strings.Contains(string(raw), testBearer) || strings.Contains(string(raw), "sk-") {
		t.Errorf("descriptor appears to carry a secret, not just a key reference: %s", raw)
	}
}

// TestPriceForNeverZeroWhileBillable proves the curated table's core invariant: a curated
// model gets its published rate, an unknown model falls to the conservative non-zero default,
// and no dimension is ever "0"/empty while the model is billable (the "Free"-but-charged
// divergence the boundary closes). Offline, pure data.
func TestPriceForNeverZeroWhileBillable(t *testing.T) {
	cases := []string{
		"meta-llama/Meta-Llama-3.1-8B-Instruct", // curated exact
		"deepseek-ai/DeepSeek-V3",               // curated exact
		"Qwen/Qwen2.5-72B-Instruct",             // curated exact (mixed case)
		"some-lab/Brand-New-70B-Preview",        // family fallback (70b)
		"totally/unknown-model-xyz",             // conservative default
	}
	for _, id := range cases {
		p := priceFor(id)
		if p.Prompt == "" || p.Prompt == "0" {
			t.Errorf("priceFor(%q).Prompt = %q, want non-zero (never Free-but-charged)", id, p.Prompt)
		}
		if p.Completion == "" || p.Completion == "0" {
			t.Errorf("priceFor(%q).Completion = %q, want non-zero", id, p.Completion)
		}
		if mustFloat(t, p.Prompt) <= 0 || mustFloat(t, p.Completion) <= 0 {
			t.Errorf("priceFor(%q) = %+v, want strictly positive dimensions", id, p)
		}
	}
	// Exact curated value round-trips to the expected per-token string (0.03/MTok input).
	if got := priceFor("meta-llama/Meta-Llama-3.1-8B-Instruct").Prompt; got != "0.00000003" {
		t.Errorf("curated 8B prompt price = %q, want 0.00000003", got)
	}
}
