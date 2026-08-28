package fireworks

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

// GROUND SOURCE (always-on, deterministic): the emitted Fireworks adapter is exercised over a
// REAL OpenAI-compatible HTTP server on a real loopback socket. Because Fireworks is BEARER-
// keyed, the server asserts the adapter injected the seam-resolved bearer at egress. The catalog
// is curated (static), so Models() is a deterministic offline normalization. The REAL EXTERNAL
// round-trip lives in fireworks_live_test.go behind `-tags livevendor`.

const testBearer = "fireworks-test-operator-secret"

const egressLlama70B = "accounts/fireworks/models/llama-v3p3-70b-instruct"

func newVendorServer(t *testing.T, gotAuth *string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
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
		_, _ = w.Write([]byte(`{"id":"chatcmpl-fw-1","object":"chat.completion","created":1782826230,` +
			`"model":"` + egressLlama70B + `","choices":[{"index":0,"message":{"role":"assistant","content":"pong"},` +
			`"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func writeSSE(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	fl, ok := w.(http.Flusher)
	if !ok {
		t.Fatal("test server response is not flushable")
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	frames := []string{
		`{"id":"chatcmpl-fw-2","object":"chat.completion.chunk","created":1782826230,"model":"` + egressLlama70B + `","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`,
		`{"id":"chatcmpl-fw-2","object":"chat.completion.chunk","created":1782826230,"model":"` + egressLlama70B + `","choices":[{"index":0,"delta":{"content":"Hello"}}]}`,
		`{"id":"chatcmpl-fw-2","object":"chat.completion.chunk","created":1782826230,"model":"` + egressLlama70B + `","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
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

func credCtx(t *testing.T) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	return adapter.WithProviderCredential(ctx, testBearer), cancel
}

func TestGroundSource_ChatRoundTrip(t *testing.T) {
	var gotAuth string
	a := newAdapterFor(newVendorServer(t, &gotAuth))
	ctx, cancel := credCtx(t)
	defer cancel()

	resp, err := a.Chat(ctx, adapter.ChatRequest{
		Model:    egressLlama70B,
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("Reply with exactly the word: pong")}},
	})
	if err != nil {
		t.Fatalf("chat round-trip failed: %v", err)
	}
	if gotAuth != "Bearer "+testBearer {
		t.Errorf("vendor Authorization = %q, want %q (seam credential at egress)", gotAuth, "Bearer "+testBearer)
	}
	if resp.Object != "chat.completion" {
		t.Errorf("object = %q, want chat.completion", resp.Object)
	}
	if len(resp.Choices) == 0 || strings.TrimSpace(string(resp.Choices[0].Message.Content)) == "" {
		t.Fatalf("no assistant content returned: %+v", resp.Choices)
	}
	if resp.Choices[0].FinishReason != "stop" {
		t.Errorf("finish_reason = %q, want stop", resp.Choices[0].FinishReason)
	}
	if resp.Usage == nil || resp.Usage.PromptTokens != 11 || resp.Usage.CompletionTokens != 7 {
		t.Errorf("relayed usage wrong: %+v", resp.Usage)
	}
	raw, _ := json.Marshal(resp)
	for _, forbidden := range []string{`"cost"`, `"is_byok"`} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("adapter response contains %s — metering leaked into the adapter", forbidden)
		}
	}
}

func TestGroundSource_ChatStream(t *testing.T) {
	a := newAdapterFor(newVendorServer(t, nil))
	ctx, cancel := credCtx(t)
	defer cancel()

	var chunks int
	var sawChunkObject, sawFinish bool
	var content strings.Builder
	err := a.ChatStream(ctx, adapter.ChatRequest{
		Model:    egressLlama70B,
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
}

func TestGroundSource_ModelsMirrorOracleShape(t *testing.T) {
	a := New()
	models, err := a.Models(context.Background())
	if err != nil {
		t.Fatalf("model catalog failed: %v", err)
	}
	if len(models) == 0 {
		t.Fatal("no models in curated catalog")
	}
	for _, m := range models {
		if !strings.Contains(m.ID, "/") {
			t.Errorf("model id %q is not author-namespaced (canonical id)", m.ID)
		}
		if m.CanonicalSlug == "" {
			t.Errorf("model %q missing canonical_slug", m.ID)
		}
		if m.ContextLength <= 0 {
			t.Errorf("model %q missing context_length", m.ID)
		}
		if len(m.Architecture.InputModalities) == 0 || len(m.Architecture.OutputModalities) == 0 {
			t.Errorf("model %q missing architecture modalities", m.ID)
		}
		assertUSDString(t, m.ID, "prompt", m.Pricing.Prompt, true)
		assertUSDString(t, m.ID, "completion", m.Pricing.Completion, true)
		if m.Pricing.Prompt == "0" && m.Pricing.Completion == "0" {
			t.Errorf("model %q is priced 0/0 — never bill 0 while billable", m.ID)
		}
		assertOracleModelKeys(t, m)
	}
	var sawLlama bool
	for _, m := range models {
		if m.ID == "meta-llama/llama-3.3-70b-instruct" {
			sawLlama = true
		}
	}
	if !sawLlama {
		t.Error("curated catalog missing the shared canonical id meta-llama/llama-3.3-70b-instruct")
	}
}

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
		t.Errorf("auth.key_env = %q, want %q", d.Auth.KeyEnv, KeyEnv)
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
	raw, _ := json.Marshal(d)
	if strings.Contains(string(raw), testBearer) {
		t.Errorf("descriptor appears to carry a secret: %s", raw)
	}
}
