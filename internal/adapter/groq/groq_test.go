package groq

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

// GROUND SOURCE (always-on, deterministic): the emitted Groq adapter is exercised over a
// REAL OpenAI-compatible HTTP server on a real loopback socket — real request/JSON/SSE/
// discovery wire, nothing stubbed in-process at the HTTP boundary. The server faithfully
// emulates Groq's wire (its OpenAI-list /models discovery with the context_window extension,
// its /chat/completions path + SSE), so the adapter's real translation/normalization code
// runs end to end. Because Groq is BEARER-keyed, the server also asserts the adapter injected
// the seam-resolved bearer at egress (proving credential custody rides the seam, not a
// hardcoded key). The REAL EXTERNAL Groq round-trip lives in groq_live_test.go behind
// `-tags livevendor` (a flaky/keyed third party must not gate CI — CLAUDE.md rule 8).

const testBearer = "gsk-test-operator-secret"

// newVendorServer stands up a real HTTP server speaking Groq's wire. It records the last
// Authorization header so tests can prove the bearer rode out at egress.
func newVendorServer(t *testing.T, gotAuth *string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()

	// Groq discovery: the standard OpenAI "list" envelope, with Groq's context_window and
	// max_completion_tokens extensions the adapter must NORMALIZE to oracle §1.3.
	mux.HandleFunc("/models", func(w http.ResponseWriter, r *http.Request) {
		if gotAuth != nil {
			*gotAuth = r.Header.Get("Authorization")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[` +
			`{"id":"llama-3.3-70b-versatile","object":"model","created":1733447754,"owned_by":"Meta",` +
			`"active":true,"context_window":131072,"max_completion_tokens":32768},` +
			`{"id":"retired-model","object":"model","created":1700000000,"owned_by":"Groq","active":false,` +
			`"context_window":8192,"max_completion_tokens":4096}]}`))
	})

	// Groq chat endpoint (standard OpenAI /chat/completions).
	mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, r *http.Request) {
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
		_, _ = w.Write([]byte(`{"id":"chatcmpl-groq-1","object":"chat.completion","created":1782826230,` +
			`"model":"llama-3.3-70b-versatile","choices":[{"index":0,"message":{"role":"assistant","content":"pong"},` +
			`"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`))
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
		`{"id":"chatcmpl-groq-2","object":"chat.completion.chunk","created":1782826230,"model":"llama-3.3-70b-versatile","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`,
		`{"id":"chatcmpl-groq-2","object":"chat.completion.chunk","created":1782826230,"model":"llama-3.3-70b-versatile","choices":[{"index":0,"delta":{"content":"Hello"}}]}`,
		`{"id":"chatcmpl-groq-2","object":"chat.completion.chunk","created":1782826230,"model":"llama-3.3-70b-versatile","choices":[{"index":0,"delta":{"content":" there."}}]}`,
		`{"id":"chatcmpl-groq-2","object":"chat.completion.chunk","created":1782826230,"model":"llama-3.3-70b-versatile","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	}
	for _, f := range frames {
		_, _ = w.Write([]byte("data: " + f + "\n\n"))
		fl.Flush()
	}
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
	fl.Flush()
}

func newAdapterFor(srv *httptest.Server) *Adapter {
	a := New()
	a.BaseURL = srv.URL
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
		Model:    "llama-3.3-70b-versatile",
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
	// Relayed token envelope — counts only, NO cost.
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
		Model:    "llama-3.3-70b-versatile",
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

// TestGroundSource_ModelsMirrorOracleShape: Models() discovers the Groq catalog over a real
// socket and normalizes the OpenAI-list shape (with Groq's context_window extension) to the
// oracle GET /models model shape (§1.3), with USD-string LIST PRICE and author/slug ids.
// Inactive models are dropped.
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
	if len(models) != 1 {
		t.Fatalf("normalized %d models, want 1 (inactive dropped): %+v", len(models), models)
	}
	m := models[0]
	if m.ID != "groq/llama-3.3-70b-versatile" {
		t.Errorf("normalized id = %q, want groq/llama-3.3-70b-versatile", m.ID)
	}
	if m.CanonicalSlug == "" {
		t.Errorf("model %q missing canonical_slug", m.ID)
	}
	if m.ContextLength != 131072 {
		t.Errorf("model %q context_length = %d, want 131072 (from vendor context_window)", m.ID, m.ContextLength)
	}
	if m.TopProvider.MaxCompletionTokens != 32768 {
		t.Errorf("model %q max_completion_tokens = %d, want 32768", m.ID, m.TopProvider.MaxCompletionTokens)
	}
	if len(m.Architecture.InputModalities) == 0 || len(m.Architecture.OutputModalities) == 0 {
		t.Errorf("model %q missing architecture modalities", m.ID)
	}
	assertUSDString(t, m.ID, "prompt", m.Pricing.Prompt, true)
	assertUSDString(t, m.ID, "completion", m.Pricing.Completion, true)
	assertOracleModelKeys(t, m)
	t.Logf("discovered %d model(s); first id=%s ctx=%d", len(models), m.ID, m.ContextLength)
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
	if strings.Contains(string(raw), "gsk_") || strings.Contains(string(raw), "gsk-") {
		t.Errorf("descriptor appears to carry a secret, not just a key reference: %s", raw)
	}
}
