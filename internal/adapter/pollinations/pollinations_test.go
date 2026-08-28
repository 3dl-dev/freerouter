package pollinations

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

// GROUND SOURCE (always-on, deterministic): the reference adapter is exercised over a REAL
// OpenAI-compatible HTTP server on a real loopback socket — real request/JSON/SSE/discovery
// wire, nothing stubbed in-process at the HTTP boundary. The server faithfully emulates the
// Pollinations vendor wire (its /models discovery shape, its /openai chat path + SSE), so
// the adapter's real translation/normalization code runs end to end.
//
// A LOCAL OpenAI-compatible endpoint is the ground-source pattern this project already uses
// for real metering round-trips (docs/dev/forge-instance.md) and is exactly what the item's
// done-condition endorses ("e.g. a local or free OpenAI-compatible endpoint … so the
// round-trip is real"). The REAL EXTERNAL vendor round-trip against live Pollinations is
// preserved in pollinations_live_test.go, run with `go test -tags livevendor` (kept out of
// the default gate because that free tier is intermittently down — a flaky third party must
// not gate CI).

// newVendorServer stands up a real HTTP server speaking the Pollinations wire.
func newVendorServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()

	// Vendor discovery shape (non-OpenAI) — the adapter must NORMALIZE this to oracle §1.3.
	mux.HandleFunc("/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"name":"openai-fast","description":"GPT-OSS 20B Reasoning LLM (OVH)",` +
			`"reasoning":true,"tier":"anonymous","community":false,"input_modalities":["text"],` +
			`"output_modalities":["text"],"tools":true,"aliases":["openai","gpt-oss","gpt-oss-20b"],` +
			`"vision":false,"audio":false}]`))
	})

	// OpenAI-compatible chat endpoint (the vendor exposes it at /openai).
	mux.HandleFunc("/openai", func(w http.ResponseWriter, r *http.Request) {
		// Attribution: the adapter must send the anonymous-tier referrer (oracle §1.1 analogue).
		if got := r.URL.Query().Get("referrer"); got != "freerouter" {
			t.Errorf("vendor did not receive expected referrer attribution, got %q", got)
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
		_, _ = w.Write([]byte(`{"id":"chatcmpl-local-1","object":"chat.completion","created":1782826230,` +
			`"model":"gpt-oss-20b","choices":[{"index":0,"message":{"role":"assistant","content":"pong"},` +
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
		`{"id":"chatcmpl-local-2","object":"chat.completion.chunk","created":1782826230,"model":"gpt-oss-20b","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`,
		`{"id":"chatcmpl-local-2","object":"chat.completion.chunk","created":1782826230,"model":"gpt-oss-20b","choices":[{"index":0,"delta":{"content":"Hello"}}]}`,
		`{"id":"chatcmpl-local-2","object":"chat.completion.chunk","created":1782826230,"model":"gpt-oss-20b","choices":[{"index":0,"delta":{"content":" there."}}]}`,
		`{"id":"chatcmpl-local-2","object":"chat.completion.chunk","created":1782826230,"model":"gpt-oss-20b","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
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

// TestGroundSource_ChatRoundTrip: the reference adapter performs a real chat round-trip over
// a real HTTP socket and returns an OpenAI-compatible response. Proves the adapter meters
// NOTHING — it relays token counts and injects no cost/is_byok.
func TestGroundSource_ChatRoundTrip(t *testing.T) {
	a := newAdapterFor(newVendorServer(t))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	resp, err := a.Chat(ctx, adapter.ChatRequest{
		Model:    "openai-fast",
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("Reply with exactly the word: pong")}},
	})
	if err != nil {
		t.Fatalf("chat round-trip failed: %v", err)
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
	a := newAdapterFor(newVendorServer(t))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var chunks int
	var sawChunkObject, sawFinish bool
	var content strings.Builder
	err := a.ChatStream(ctx, adapter.ChatRequest{
		Model:    "openai-fast",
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

// TestGroundSource_ModelsMirrorOracleShape: Models() discovers the vendor catalog over a real
// socket and normalizes it to the oracle GET /models model shape (§1.3), with USD-string
// LIST PRICE and author/slug ids.
func TestGroundSource_ModelsMirrorOracleShape(t *testing.T) {
	a := newAdapterFor(newVendorServer(t))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	models, err := a.Models(ctx)
	if err != nil {
		t.Fatalf("model discovery failed: %v", err)
	}
	if len(models) == 0 {
		t.Fatal("no models discovered")
	}
	for _, m := range models {
		if !strings.HasPrefix(m.ID, Slug+"/") {
			t.Errorf("model id %q is not author/slug under %q", m.ID, Slug)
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
		assertUSDString(t, m.ID, "request", m.Pricing.Request, false)
		assertOracleModelKeys(t, m)
	}
	if models[0].ID != "pollinations/openai-fast" {
		t.Errorf("normalized id = %q, want pollinations/openai-fast", models[0].ID)
	}
	t.Logf("discovered %d model(s); first id=%s pricing.prompt=%q", len(models), models[0].ID, models[0].Pricing.Prompt)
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
// object's required shape. Offline (static descriptor).
func TestDescriptorMirrorsOracleSchema(t *testing.T) {
	d := New().Descriptor()
	if d.Slug != Slug {
		t.Errorf("slug = %q, want %q", d.Slug, Slug)
	}
	if d.BaseURL == "" {
		t.Error("base_url is empty")
	}
	if d.Auth.Scheme == "" {
		t.Error("auth.scheme is empty")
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
	// Keyless vendor: descriptor carries no secret and no key reference.
	if d.Auth.KeyEnv != "" {
		t.Errorf("keyless vendor should carry no key reference, got key_env=%q", d.Auth.KeyEnv)
	}
}
