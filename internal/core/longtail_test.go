package core_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/adapter/generic"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// longTailBody is a drop-in OpenAI/OpenRouter request carrying the full oracle §1.2 long
// tail: the OpenAI-standard sampling controls, the structured tools/response_format fields,
// the OpenRouter provider/models/reasoning routing directives, plus two genuinely unknown
// fields (plugins, transforms) that must survive as Extra. `stop` is a STRING here to prove
// the string-or-array oracle shape round-trips unchanged.
func longTailBody(model string) string {
	return `{
		"model": "` + model + `",
		"messages": [{"role":"user","content":"hello long tail"}],
		"temperature": 0.7,
		"top_p": 0.9,
		"max_tokens": 128,
		"stop": "END",
		"frequency_penalty": 0.5,
		"presence_penalty": 0.25,
		"seed": 42,
		"tools": [{"type":"function","function":{"name":"get_weather"}}],
		"tool_choice": "auto",
		"response_format": {"type":"json_object"},
		"reasoning": {"effort":"high"},
		"provider": {"order":["openai"],"allow_fallbacks":false},
		"models": ["openai/gpt-x","openai/gpt-y"],
		"plugins": [{"id":"web-search"}],
		"transforms": ["middle-out"]
	}`
}

// echoUpstream is a real local OpenAI-compatible server that RECORDS the exact request body
// it received (so the test can assert which fields the router→adapter threaded to the wire)
// and returns a valid non-streaming chat.completion.
func echoUpstream(t *testing.T) (*httptest.Server, func() map[string]any) {
	t.Helper()
	var (
		mu   sync.Mutex
		last map[string]any
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		last = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-echo","object":"chat.completion","created":1700000000,` +
			`"model":"gpt-x","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},` +
			`"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, func() map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return last
	}
}

// TestLongTailFieldsThreadToUpstream is the ground-source DoD for freerouter-daf: a chat
// request carrying the oracle §1.2 long-tail fields is POSTed to the REAL /chat/completions
// handler, routed through the metered egress into a REAL local upstream that echoes its
// received body — and the test asserts every threaded field arrived on the wire, that the
// descriptor's UnsupportedParams entry ("reasoning") was DROPPED, and that a genuinely
// unknown field (plugins/transforms) survived verbatim via Extra. Nothing is mocked at the
// meter or provider boundary; the descriptor-driven generic adapter applies the field-map.
func TestLongTailFieldsThreadToUpstream(t *testing.T) {
	f := metertest.New(t)
	up, received := echoUpstream(t)

	// A pure descriptor for the fixture's vendor/model pointing at the echo upstream. It
	// declares "reasoning" as an UNSUPPORTED param, so the field-map must drop it at egress
	// while every other long-tail field passes through.
	desc := adapter.ProviderDescriptor{
		Slug:        f.Vendor,
		DisplayName: "Echo Upstream",
		BaseURL:     up.URL,
		Auth:        adapter.Auth{Scheme: "bearer", CredentialSource: "operator"},
		OpenAICompat: adapter.OpenAICompat{
			ChatCompletionsPath: "/chat/completions",
			Discovery:           generic.DiscoveryStatic,
			Streaming:           "sse",
			Supports:            []string{"tools", "tool_choice", "response_format", "stream"},
			UnsupportedParams:   []string{"reasoning"}, // vendor rejects reasoning -> dropped
		},
	}
	models := []adapter.Model{{
		ID:            f.Model,
		CanonicalSlug: f.Model,
		Name:          f.Model,
		ContextLength: 8192,
		Architecture: adapter.Architecture{
			InputModalities:  []string{"text"},
			OutputModalities: []string{"text"},
		},
		Pricing:     adapter.Pricing{Prompt: "0", Completion: "0"},
		TopProvider: adapter.TopProvider{ContextLength: 8192},
	}}

	c := catalog.New()
	if err := c.Register(context.Background(), generic.New(desc, models, nil)); err != nil {
		t.Fatalf("register generic adapter: %v", err)
	}

	h := core.NewHandler(core.Config{
		Meter:   f.Meter,
		Catalog: c,
		Now:     func() time.Time { return time.Unix(1700000000, 0) },
		NewID:   func() string { return "chatcmpl-test" },
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(longTailBody(f.Model)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, b)
	}

	got := received()
	if got == nil {
		t.Fatal("upstream never received a request body")
	}

	// Every threaded field arrived on the wire, shapes mirrored verbatim.
	if got["temperature"] != 0.7 {
		t.Errorf("temperature = %v, want 0.7", got["temperature"])
	}
	if got["top_p"] != 0.9 {
		t.Errorf("top_p = %v, want 0.9", got["top_p"])
	}
	if got["max_tokens"] != float64(128) {
		t.Errorf("max_tokens = %v, want 128", got["max_tokens"])
	}
	if got["stop"] != "END" { // string shape preserved (not coerced to array)
		t.Errorf("stop = %v (%T), want string \"END\"", got["stop"], got["stop"])
	}
	if got["frequency_penalty"] != 0.5 {
		t.Errorf("frequency_penalty = %v, want 0.5", got["frequency_penalty"])
	}
	if got["presence_penalty"] != 0.25 {
		t.Errorf("presence_penalty = %v, want 0.25", got["presence_penalty"])
	}
	if got["seed"] != float64(42) {
		t.Errorf("seed = %v, want 42", got["seed"])
	}
	for _, key := range []string{"tools", "tool_choice", "response_format", "provider", "models", "plugins", "transforms"} {
		if _, ok := got[key]; !ok {
			t.Errorf("upstream body missing threaded field %q", key)
		}
	}
	// provider routing object mirrored verbatim.
	if prov, ok := got["provider"].(map[string]any); !ok || prov["allow_fallbacks"] != false {
		t.Errorf("provider object not mirrored: %v", got["provider"])
	}
	// models fallback array mirrored verbatim.
	if models, ok := got["models"].([]any); !ok || len(models) != 2 || models[0] != "openai/gpt-x" {
		t.Errorf("models fallback array not mirrored: %v", got["models"])
	}

	// The descriptor's UnsupportedParams entry was dropped, not sent (not erroring).
	if _, present := got["reasoning"]; present {
		t.Errorf("reasoning was NOT dropped despite being an UnsupportedParam: %v", got["reasoning"])
	}

	// The request actually metered (ground-source: the seam settled one event).
	if f.RecordedEventCount() != 1 {
		t.Fatalf("recorded events = %d, want 1 (long-tail request still metered)", f.RecordedEventCount())
	}
}

// messageLongTailBody is a multi-turn AGENTIC tool-calling body carrying the full oracle §1.2
// MESSAGE-object long tail (freerouter-be7): an assistant `tool_calls` turn (content omitted),
// a `tool` result message (name + tool_call_id + string content), and a user turn with
// MULTIPART array content — plus a genuinely unknown message field (`cache_control`) that must
// survive verbatim via the per-message Extra.
func messageLongTailBody(model string) string {
	return `{
		"model": "` + model + `",
		"messages": [
			{
				"role": "assistant",
				"tool_calls": [{"id":"call_abc","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]
			},
			{
				"role": "tool",
				"tool_call_id": "call_abc",
				"name": "get_weather",
				"content": "72F and sunny"
			},
			{
				"role": "user",
				"content": [
					{"type":"text","text":"describe this"},
					{"type":"image_url","image_url":{"url":"https://example.com/x.png"}}
				],
				"cache_control": {"type":"ephemeral"}
			}
		]
	}`
}

// TestMessageObjectLongTailThreadsToUpstream is the ground-source DoD for freerouter-be7: a
// multi-turn tool-calling body (assistant tool_calls → tool result → multipart content) is
// POSTed to the REAL metered /chat/completions handler and routed through the REAL provider
// adapter (the fixture's upstreamProvider, whose post() marshals via ToMap+MapRequest) into a
// REAL local upstream — and every message field is asserted to arrive intact, and it still
// meters. Nothing is mocked at the meter or provider boundary.
func TestMessageObjectLongTailThreadsToUpstream(t *testing.T) {
	f := metertest.New(t)

	h := core.NewHandler(core.Config{
		Meter:   f.Meter,
		Catalog: f.Catalog(t), // upstreamProvider → f.Upstream mock; post() uses ToMap+MapRequest
		Now:     func() time.Time { return time.Unix(1700000000, 0) },
		NewID:   func() string { return "chatcmpl-test" },
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(messageLongTailBody(f.Model)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, b)
	}

	// The full request reached the REAL upstream — inspect the message objects it received.
	got := f.Upstream.LastRequest()
	if len(got.Messages) != 3 {
		t.Fatalf("upstream received %d messages, want 3", len(got.Messages))
	}
	asst, tool, user := got.Messages[0], got.Messages[1], got.Messages[2]

	// (1) Assistant tool_calls turn: tool_calls threaded verbatim; content omitted (omitempty).
	if asst.Role != "assistant" {
		t.Errorf("message[0].role = %q, want assistant", asst.Role)
	}
	if len(asst.Content) != 0 {
		t.Errorf("assistant content should be omitted for a tool_calls-only turn, got %s", asst.Content)
	}
	if !strings.Contains(string(asst.ToolCalls), "get_weather") || !strings.Contains(string(asst.ToolCalls), "call_abc") {
		t.Errorf("assistant tool_calls not threaded verbatim: %s", asst.ToolCalls)
	}

	// (2) Tool result message: name + tool_call_id + string content all arrived.
	if tool.Role != "tool" {
		t.Errorf("message[1].role = %q, want tool", tool.Role)
	}
	if tool.Name != "get_weather" {
		t.Errorf("tool message name = %q, want get_weather", tool.Name)
	}
	if tool.ToolCallID != "call_abc" {
		t.Errorf("tool message tool_call_id = %q, want call_abc", tool.ToolCallID)
	}
	if string(tool.Content) != `"72F and sunny"` {
		t.Errorf("tool message content = %s, want JSON string \"72F and sunny\"", tool.Content)
	}

	// (3) Multipart content array mirrored verbatim (NOT coerced to a scalar string).
	if user.Role != "user" {
		t.Errorf("message[2].role = %q, want user", user.Role)
	}
	if trimmed := strings.TrimSpace(string(user.Content)); !strings.HasPrefix(trimmed, "[") {
		t.Errorf("user content not preserved as an array: %s", user.Content)
	}
	if !strings.Contains(string(user.Content), "image_url") {
		t.Errorf("multipart image_url content part dropped: %s", user.Content)
	}
	// An unknown message field survived verbatim via per-message Extra (nothing dropped).
	if _, ok := user.Extra["cache_control"]; !ok {
		t.Errorf("unknown message field cache_control was dropped; Extra=%v", user.Extra)
	}

	// Ground-source: the tool-calling request still metered (one settled event).
	if f.RecordedEventCount() != 1 {
		t.Fatalf("recorded events = %d, want 1 (tool-calling request still metered)", f.RecordedEventCount())
	}
}

// TestChatCompletionRequest_MirrorsOracleRoundTrip proves the decode side: a full oracle
// §1.2 body unmarshals with the named fields typed and every unknown field captured into
// Extra (unknown-field tolerant), and no known field leaks into Extra. This is the mirror
// contract the router relies on before toAdapterRequest threads the request onward.
func TestChatCompletionRequest_MirrorsOracleRoundTrip(t *testing.T) {
	var req core.ChatCompletionRequest
	if err := json.Unmarshal([]byte(longTailBody("openai/gpt-x")), &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if req.Temperature == nil || *req.Temperature != 0.7 {
		t.Errorf("Temperature = %v, want 0.7", req.Temperature)
	}
	if req.MaxTokens == nil || *req.MaxTokens != 128 {
		t.Errorf("MaxTokens = %v, want 128", req.MaxTokens)
	}
	if req.Seed == nil || *req.Seed != 42 {
		t.Errorf("Seed = %v, want 42", req.Seed)
	}
	if string(req.Stop) != `"END"` {
		t.Errorf("Stop raw = %s, want \"END\" (string shape preserved)", req.Stop)
	}
	if len(req.Tools) == 0 || !strings.Contains(string(req.Tools), "get_weather") {
		t.Errorf("Tools not preserved verbatim: %s", req.Tools)
	}
	if len(req.Provider) == 0 || !strings.Contains(string(req.Provider), "allow_fallbacks") {
		t.Errorf("Provider routing object not preserved: %s", req.Provider)
	}
	if len(req.Models) != 2 || req.Models[0] != "openai/gpt-x" {
		t.Errorf("Models fallback array = %v, want two ids", req.Models)
	}

	// Unknown fields captured; known fields NOT duplicated into Extra.
	for _, k := range []string{"plugins", "transforms"} {
		if _, ok := req.Extra[k]; !ok {
			t.Errorf("Extra missing unknown field %q", k)
		}
	}
	for _, k := range []string{"model", "temperature", "tools", "provider", "models", "reasoning"} {
		if _, leaked := req.Extra[k]; leaked {
			t.Errorf("known field %q leaked into Extra", k)
		}
	}
}
