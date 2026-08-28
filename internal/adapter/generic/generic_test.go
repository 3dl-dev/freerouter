package generic

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
)

// GROUND SOURCE (always-on, deterministic): the descriptor-driven adapter is exercised over
// REAL OpenAI-compatible HTTP servers on real loopback sockets — real request/JSON/SSE/
// discovery wire, nothing stubbed in-process at the provider boundary. Two REAL vendors are
// re-expressed as PURE DESCRIPTORS (data literals below, zero vendor Go) and driven through
// the SAME conformance the hand-built groq/pollinations adapters pass today:
//
//   - Groq   → discovery "openai_list": OpenAI-list /models with context_window/active
//              extensions, bearer auth injected via the seam at egress.
//   - Pollinations → discovery "static": bespoke discovery body is gone; the model list is
//              carried inline; the anonymous-tier referrer rides as a query "credential".
//
// This is the 0.3 keystone proof: a provider is DATA (a ProviderDescriptor), not compiled Go.

// ── Groq re-expressed as a PURE descriptor (openai_list). Zero Go beyond this literal. ──
func groqDescriptor(baseURL string) adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:        "groq",
		DisplayName: "Groq",
		BaseURL:     baseURL,
		Auth: adapter.Auth{
			Scheme:           "bearer",
			CredentialSource: "operator",
			KeyEnv:           "GROQ_API_KEY", // reference only — the secret rides the seam
		},
		OpenAICompat: adapter.OpenAICompat{
			ChatCompletionsPath: "/chat/completions",
			ModelsPath:          "/models",
			Discovery:           DiscoveryOpenAIList,
			Streaming:           "sse",
			Supports:            []string{"tools", "tool_choice", "response_format", "stream"},
			FieldMap:            map[string]string{},
			UnsupportedParams:   []string{},
			FinishReasonMap:     map[string]string{},
		},
		DataPolicy: adapter.DataPolicy{Retention: "unknown", TosURL: "https://groq.com/terms-of-use/", Regions: []string{"us"}},
	}
}

// ── Pollinations re-expressed as a PURE descriptor (static) + inline model list. ──
func pollinationsDescriptor(baseURL string) adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:        "pollinations",
		DisplayName: "Pollinations (anonymous)",
		BaseURL:     baseURL,
		Auth: adapter.Auth{
			// The anonymous-tier attribution referrer is a non-secret query credential, injected
			// via the same seam ctx the router uses. A genuinely keyless vendor would use "none".
			Scheme:           "query",
			CredentialSource: "operator",
			QueryParam:       "referrer",
		},
		OpenAICompat: adapter.OpenAICompat{
			ChatCompletionsPath: "/openai",
			Discovery:           DiscoveryStatic,
			Streaming:           "sse",
			Supports:            []string{"tools", "response_format", "reasoning", "stream"},
			FieldMap:            map[string]string{},
			UnsupportedParams:   []string{},
			FinishReasonMap:     map[string]string{},
		},
		DataPolicy: adapter.DataPolicy{Retention: "unknown", TosURL: "https://pollinations.ai/terms"},
	}
}

// pollinationsStaticModels is the inline catalog a provider enters in-app for a static-
// discovery vendor (docs/design/two-sided-supply.md §1.3), already oracle §1.3-shaped.
func pollinationsStaticModels() []adapter.Model {
	return []adapter.Model{{
		ID:            "pollinations/openai-fast",
		CanonicalSlug: "pollinations/openai-fast",
		Name:          "GPT-OSS 20B Reasoning LLM (OVH)",
		ContextLength: 131072,
		Architecture: adapter.Architecture{
			InputModalities:  []string{"text"},
			OutputModalities: []string{"text"},
			Tokenizer:        "GPT",
		},
		Pricing:     adapter.Pricing{Prompt: "0", Completion: "0", Request: "0"},
		TopProvider: adapter.TopProvider{ContextLength: 131072},
	}}
}

// ── Local vendor wire servers (identical shapes to groq_test.go / pollinations_test.go). ──

func groqWireServer(t *testing.T, gotAuth *string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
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
	mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if gotAuth != nil {
			*gotAuth = r.Header.Get("Authorization")
		}
		serveChat(t, w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func pollinationsWireServer(t *testing.T, gotReferrer *string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/openai", func(w http.ResponseWriter, r *http.Request) {
		if gotReferrer != nil {
			*gotReferrer = r.URL.Query().Get("referrer")
		}
		serveChat(t, w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// serveChat emulates a real OpenAI-compatible /chat endpoint: JSON for non-stream, SSE for
// stream — the shared vendor behavior both reference servers use.
func serveChat(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if stream, _ := body["stream"].(bool); stream {
		writeSSE(t, w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"id":"chatcmpl-generic-1","object":"chat.completion","created":1782826230,` +
		`"model":"served-model","choices":[{"index":0,"message":{"role":"assistant","content":"pong"},` +
		`"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`))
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
		`{"id":"c","object":"chat.completion.chunk","created":1782826230,"model":"served-model","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`,
		`{"id":"c","object":"chat.completion.chunk","created":1782826230,"model":"served-model","choices":[{"index":0,"delta":{"content":"Hello"}}]}`,
		`{"id":"c","object":"chat.completion.chunk","created":1782826230,"model":"served-model","choices":[{"index":0,"delta":{"content":" there."}}]}`,
		`{"id":"c","object":"chat.completion.chunk","created":1782826230,"model":"served-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	}
	for _, f := range frames {
		_, _ = w.Write([]byte("data: " + f + "\n\n"))
		fl.Flush()
	}
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
	fl.Flush()
}

// assertChatRoundTrip / assertChatStream are the shared conformance assertions the
// hand-built adapters' TestGroundSource_* run — applied here to the descriptor-driven one.
func assertChatRoundTrip(t *testing.T, ctx context.Context, a *Adapter) {
	t.Helper()
	resp, err := a.Chat(ctx, adapter.ChatRequest{
		Model:    "served-model",
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("Reply with exactly the word: pong")}},
	})
	if err != nil {
		t.Fatalf("chat round-trip failed: %v", err)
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

func assertChatStream(t *testing.T, ctx context.Context, a *Adapter) {
	t.Helper()
	var chunks int
	var sawChunkObject, sawFinish bool
	var content strings.Builder
	err := a.ChatStream(ctx, adapter.ChatRequest{
		Model:    "served-model",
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

// ─────────────────────────── Groq as a pure descriptor ───────────────────────────

func TestGroq_AsDescriptor_ChatRoundTrip(t *testing.T) {
	const bearer = "gsk-test-operator-secret"
	var gotAuth string
	srv := groqWireServer(t, &gotAuth)
	a := New(groqDescriptor(srv.URL), nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = adapter.WithProviderCredential(ctx, bearer)

	assertChatRoundTrip(t, ctx, a)
	// The seam bearer rode out at egress (custody materializes only at the provider call).
	if gotAuth != "Bearer "+bearer {
		t.Errorf("vendor Authorization = %q, want %q (seam credential at egress)", gotAuth, "Bearer "+bearer)
	}
}

func TestGroq_AsDescriptor_ChatStream(t *testing.T) {
	srv := groqWireServer(t, nil)
	a := New(groqDescriptor(srv.URL), nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = adapter.WithProviderCredential(ctx, "gsk-test-operator-secret")
	assertChatStream(t, ctx, a)
}

// TestGroq_AsDescriptor_ModelsMirrorOracleShape: openai_list discovery normalizes the Groq
// list body (with the context_window/active extensions) to the oracle §1.3 model shape,
// dropping inactive models — the same assertions groq_test.go's TestGroundSource make.
func TestGroq_AsDescriptor_ModelsMirrorOracleShape(t *testing.T) {
	const bearer = "gsk-test-operator-secret"
	var gotAuth string
	srv := groqWireServer(t, &gotAuth)
	a := New(groqDescriptor(srv.URL), nil, nil)
	ctx := adapter.WithProviderCredential(context.Background(), bearer)

	models, err := a.Models(ctx)
	if err != nil {
		t.Fatalf("model discovery failed: %v", err)
	}
	if gotAuth != "Bearer "+bearer {
		t.Errorf("discovery Authorization = %q, want seam bearer", gotAuth)
	}
	if len(models) != 1 {
		t.Fatalf("normalized %d models, want 1 (inactive dropped): %+v", len(models), models)
	}
	m := models[0]
	if m.ID != "groq/llama-3.3-70b-versatile" {
		t.Errorf("normalized id = %q, want groq/llama-3.3-70b-versatile", m.ID)
	}
	if m.ContextLength != 131072 {
		t.Errorf("context_length = %d, want 131072 (from vendor context_window)", m.ContextLength)
	}
	if m.TopProvider.MaxCompletionTokens != 32768 {
		t.Errorf("max_completion_tokens = %d, want 32768", m.TopProvider.MaxCompletionTokens)
	}
	assertOracleModelShape(t, m)
}

// ────────────────────────── Pollinations as a pure descriptor ──────────────────────────

func TestPollinations_AsDescriptor_ChatRoundTrip(t *testing.T) {
	var gotReferrer string
	srv := pollinationsWireServer(t, &gotReferrer)
	a := New(pollinationsDescriptor(srv.URL), pollinationsStaticModels(), nil)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// The anonymous-tier referrer attribution rides the same seam credential path.
	ctx = adapter.WithProviderCredential(ctx, "freerouter")

	assertChatRoundTrip(t, ctx, a)
	if gotReferrer != "freerouter" {
		t.Errorf("vendor referrer = %q, want freerouter (query attribution at egress)", gotReferrer)
	}
}

func TestPollinations_AsDescriptor_ChatStream(t *testing.T) {
	srv := pollinationsWireServer(t, nil)
	a := New(pollinationsDescriptor(srv.URL), pollinationsStaticModels(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = adapter.WithProviderCredential(ctx, "freerouter")
	assertChatStream(t, ctx, a)
}

// TestPollinations_AsDescriptor_StaticModels: static discovery serves the inline model list
// (the provider's in-app catalog) normalized to the oracle §1.3 shape — no live discovery,
// no bespoke Go, exactly how Pollinations is re-expressed as data.
func TestPollinations_AsDescriptor_StaticModels(t *testing.T) {
	a := New(pollinationsDescriptor("https://unused.example"), pollinationsStaticModels(), nil)
	models, err := a.Models(context.Background())
	if err != nil {
		t.Fatalf("static Models() failed: %v", err)
	}
	if len(models) != 1 {
		t.Fatalf("static models = %d, want 1", len(models))
	}
	if models[0].ID != "pollinations/openai-fast" {
		t.Errorf("static model id = %q, want pollinations/openai-fast", models[0].ID)
	}
	assertOracleModelShape(t, models[0])
}

// assertOracleModelShape verifies the serialized model carries the oracle §1.3 required keys
// and USD-string pricing — the OpenRouter-parity catalog consumes it unchanged.
func assertOracleModelShape(t *testing.T, m adapter.Model) {
	t.Helper()
	if !strings.HasPrefix(m.ID, m.CanonicalSlug) && m.CanonicalSlug != m.ID {
		t.Errorf("model %q missing/!= canonical_slug %q", m.ID, m.CanonicalSlug)
	}
	if m.ContextLength <= 0 {
		t.Errorf("model %q missing context_length", m.ID)
	}
	if len(m.Architecture.InputModalities) == 0 || len(m.Architecture.OutputModalities) == 0 {
		t.Errorf("model %q missing architecture modalities", m.ID)
	}
	for _, dim := range []struct {
		name, val string
	}{{"prompt", m.Pricing.Prompt}, {"completion", m.Pricing.Completion}} {
		if dim.val == "" {
			t.Errorf("model %q pricing.%s required but empty", m.ID, dim.name)
			continue
		}
		if _, err := strconv.ParseFloat(dim.val, 64); err != nil {
			t.Errorf("model %q pricing.%s = %q not a USD string", m.ID, dim.name, dim.val)
		}
	}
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
}

// ─────────────── Zero-compile registration into the catalog (contract C-12) ───────────────

// TestDescriptorRegistersWithZeroCompile proves the keystone claim: a validated descriptor
// wraps into generic.Adapter and registers via the UNCHANGED catalog.Register — no new Go
// per provider. Both re-expressed vendors register and Route()-able from one code path.
func TestDescriptorRegistersWithZeroCompile(t *testing.T) {
	groqSrv := groqWireServer(t, nil)
	c := catalog.New()

	// Groq via openai_list discovery + a seam credential for the keyed discovery GET.
	ctx := adapter.WithProviderCredential(context.Background(), "gsk-test-operator-secret")
	if err := c.Register(ctx, New(groqDescriptor(groqSrv.URL), nil, nil)); err != nil {
		t.Fatalf("catalog.Register(groq descriptor): %v", err)
	}
	// Pollinations via the FULL onboarding bundle (descriptor + inline models), no live call.
	pollAdapter := FromOnboarding(adapter.Onboarding{
		Provider: pollinationsDescriptor("https://unused.example"),
		Models:   pollinationsStaticModels(),
	}, nil)
	if err := c.Register(context.Background(), pollAdapter); err != nil {
		t.Fatalf("catalog.Register(pollinations descriptor): %v", err)
	}

	for _, tc := range []struct{ id, vendor string }{
		{"groq/llama-3.3-70b-versatile", "groq"},
		{"pollinations/openai-fast", "pollinations"},
	} {
		prov, vendor, model, ok := c.Route(tc.id)
		if !ok {
			t.Fatalf("Route(%q) not found after zero-compile registration", tc.id)
		}
		if vendor != tc.vendor {
			t.Errorf("routed vendor = %q, want %q", vendor, tc.vendor)
		}
		if model.ID != tc.id {
			t.Errorf("routed model id = %q, want %q", model.ID, tc.id)
		}
		if _, isGeneric := prov.(*Adapter); !isGeneric {
			t.Errorf("routed provider for %q is %T, want *generic.Adapter (descriptor-driven)", tc.id, prov)
		}
		if _, ok := c.PriceSource().Price(tc.id); !ok {
			t.Errorf("PriceSource has no entry for %q", tc.id)
		}
	}
	// Inactive Groq model was dropped during normalization — not routable.
	if _, _, _, ok := c.Route("groq/retired-model"); ok {
		t.Error("inactive model unexpectedly routable")
	}
}

// TestUnknownDiscoveryModeRejected: an unrecognized discovery mode is a descriptor error,
// not a silent empty catalog — the d36 non-OpenAI shim is explicitly out of scope.
func TestUnknownDiscoveryModeRejected(t *testing.T) {
	d := groqDescriptor("https://unused.example")
	d.OpenAICompat.Discovery = "grpc-bespoke"
	if _, err := New(d, nil, nil).Models(context.Background()); err == nil {
		t.Fatal("unknown discovery mode should error, got nil")
	}
}

// TestGenericAdapterCarriesNoMeteringField re-asserts the boundary structurally on the
// keystone type: generic.Adapter holds only the descriptor, the model list, and an HTTP
// client — no cost/tenant/balance/byok field. (The adapter package's boundary_test guards
// the schema/wire TYPES; this guards the descriptor-driven Provider itself.)
func TestGenericAdapterCarriesNoMeteringField(t *testing.T) {
	forbidden := []string{"cost", "byok", "balance", "wallet", "ledger", "tenant", "account", "credit", "meter", "spend", "debit"}
	rt := reflect.TypeOf(Adapter{})
	for i := 0; i < rt.NumField(); i++ {
		name := strings.ToLower(rt.Field(i).Name)
		for _, bad := range forbidden {
			if strings.Contains(name, bad) {
				t.Errorf("generic.Adapter.%s crosses the meter boundary (token %q)", rt.Field(i).Name, bad)
			}
		}
	}
}
