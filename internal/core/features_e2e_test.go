package core_test

// features_e2e_test.go drives the REAL metered handler over the shared metering fixture to prove
// the epic #4 request features end-to-end — image content forwards intact, middle-out compresses
// the real egress request, and web-search grounding is injected by a configured seam / degrades
// clean by the stub — WITHOUT perturbing metering (each proof also asserts exactly one settle).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// featPrice is a simple settle price for the feature e2e tests; the assertions check event
// COUNTS (metering not perturbed), not exact cost, so any positive price serves.
var featPrice = metering.Price{InputPerMTok: 1.0, OutputPerMTok: 2.0}

func postChatBody(t *testing.T, srv *httptest.Server, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	return resp
}

// ── Multimodal: an image content part forwards INTACT to an OpenAI-compat upstream ───────────

func TestMultimodal_ImagePartForwardedIntact(t *testing.T) {
	f := metertest.New(t)
	h := core.NewHandler(core.Config{
		Meter: f.Meter, Catalog: f.Catalog(t),
		Now:   func() time.Time { return time.Unix(1700000000, 0) },
		NewID: func() string { return "chatcmpl-mm" },
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	dataURI := "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAAAAAA="
	body := `{"model":"` + metertest.DefaultModel + `","messages":[{"role":"user","content":[` +
		`{"type":"text","text":"what is in this image?"},` +
		`{"type":"image_url","image_url":{"url":"` + dataURI + `","detail":"high"}}]}]}`

	resp := postChatBody(t, srv, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	// The image part must have reached the upstream unchanged (freerouter drops no content part).
	last := f.Upstream.LastRequest()
	if len(last.Messages) != 1 {
		t.Fatalf("upstream saw %d messages, want 1", len(last.Messages))
	}
	var parts []map[string]any
	if err := json.Unmarshal(last.Messages[0].Content, &parts); err != nil {
		t.Fatalf("upstream content is not a part array: %v (%s)", err, string(last.Messages[0].Content))
	}
	foundImage := false
	for _, p := range parts {
		if p["type"] == "image_url" {
			iu, _ := p["image_url"].(map[string]any)
			if iu["url"] != dataURI {
				t.Fatalf("image url = %v, want the data URI intact", iu["url"])
			}
			if iu["detail"] != "high" {
				t.Fatalf("image detail = %v, want high (preserved)", iu["detail"])
			}
			foundImage = true
		}
	}
	if !foundImage {
		t.Fatalf("image_url part did not reach the upstream: %s", string(last.Messages[0].Content))
	}
	// Metering intact: exactly one settle for the served completion.
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("recorded events = %d, want 1 (multimodal must not perturb billing)", n)
	}
}

func TestMultimodal_MalformedImage400(t *testing.T) {
	f := metertest.New(t)
	h := core.NewHandler(core.Config{Meter: f.Meter, Catalog: f.Catalog(t)})
	srv := httptest.NewServer(h)
	defer srv.Close()

	body := `{"model":"` + metertest.DefaultModel + `","messages":[{"role":"user","content":[{"type":"image_url","image_url":{}}]}]}`
	resp := postChatBody(t, srv, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (image_url missing url)", resp.StatusCode)
	}
	// Rejected pre-reservation → nothing metered, nothing egressed.
	if n := len(f.Runtime.RecordedEvents()); n != 0 {
		t.Fatalf("recorded events = %d, want 0 (rejected at ingress)", n)
	}
	if f.Upstream.Calls() != 0 {
		t.Fatalf("upstream calls = %d, want 0", f.Upstream.Calls())
	}
}

// ── Transforms (middle-out): compresses the REAL egress request; metering stays correct ──────

// captureProvider is an adapter.Provider that egresses NOWHERE — it captures the adapter request
// it was handed and returns a canned completion, so a test can inspect exactly what reached
// egress after request prep. It reports a configurable context window (for middle-out).
type captureProvider struct {
	vendor, model string
	contextLen    int
	mu            sync.Mutex
	last          adapter.ChatRequest
	calls         int
}

func (p *captureProvider) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug: p.vendor, DisplayName: p.vendor,
		Auth:         adapter.Auth{Scheme: "bearer"},
		OpenAICompat: adapter.OpenAICompat{ChatCompletionsPath: "/v1/chat/completions", Streaming: "sse"},
	}
}

func (p *captureProvider) Models(context.Context) ([]adapter.Model, error) {
	return []adapter.Model{{ID: p.model, CanonicalSlug: p.model, Name: p.model, ContextLength: p.contextLen}}, nil
}

func (p *captureProvider) capture(req adapter.ChatRequest) {
	p.mu.Lock()
	p.last = req
	p.calls++
	p.mu.Unlock()
}

func (p *captureProvider) lastReq() adapter.ChatRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.last
}

func (p *captureProvider) Chat(_ context.Context, req adapter.ChatRequest) (adapter.ChatResponse, error) {
	p.capture(req)
	return adapter.ChatResponse{
		ID: "cap", Object: "chat.completion", Model: p.model,
		Choices: []adapter.Choice{{Index: 0, Message: adapter.Message{Role: "assistant", Content: adapter.TextContent("ok")}, FinishReason: "stop"}},
		Usage:   &adapter.Usage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120},
	}, nil
}

func (p *captureProvider) ChatStream(_ context.Context, req adapter.ChatRequest, sink func(adapter.ChatChunk) error) error {
	p.capture(req)
	_ = sink(adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{Content: "ok"}}}})
	_ = sink(adapter.ChatChunk{Usage: &adapter.Usage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120}})
	return nil
}

var _ adapter.Provider = (*captureProvider)(nil)

func TestTransforms_MiddleOutCompressesEgress(t *testing.T) {
	f := metertest.New(t)
	cp := &captureProvider{vendor: "capvendor", model: "cap/model", contextLen: 120}
	f.Runtime.SetPrice(cp.model, featPrice)
	f.Runtime.SetPrice(cp.vendor+"|"+cp.model, featPrice)
	f.Runtime.SetOperatorCredential(cp.vendor, "sk-cap")

	cat := catalog.New()
	if err := cat.Register(context.Background(), cp); err != nil {
		t.Fatalf("register capture provider: %v", err)
	}
	h := core.NewHandler(core.Config{Meter: f.Meter, Catalog: cat, Now: func() time.Time { return time.Unix(1700000000, 0) }})
	srv := httptest.NewServer(h)
	defer srv.Close()

	// system + 10 turns of ~20 words → ~204 words; budget = 120 − 20 = 100 → must compress.
	msgs := []map[string]any{{"role": "system", "content": "SYS framing prompt here"}}
	for i := 0; i < 10; i++ {
		filler := strings.TrimSpace(strings.Repeat("w ", 19))
		msgs = append(msgs, map[string]any{"role": "user", "content": "MARK" + string(rune('0'+i)) + " " + filler})
	}
	reqObj := map[string]any{"model": cp.model, "max_tokens": 20, "messages": msgs, "transforms": []string{"middle-out"}}
	b, _ := json.Marshal(reqObj)

	resp := postChatBody(t, srv, string(b))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	got := cp.lastReq()
	if len(got.Messages) >= len(msgs) {
		t.Fatalf("egress carried %d messages, want fewer than %d (middle-out did not compress)", len(got.Messages), len(msgs))
	}
	joined := egressText(got)
	for _, keep := range []string{"SYS", "MARK0", "MARK9"} {
		if !strings.Contains(joined, keep) {
			t.Fatalf("middle-out dropped %q; must keep system + head + tail. egress=%q", keep, joined)
		}
	}
	middleDropped := false
	for _, mid := range []string{"MARK4", "MARK5", "MARK6"} {
		if !strings.Contains(joined, mid) {
			middleDropped = true
		}
	}
	if !middleDropped {
		t.Fatalf("no middle turn dropped; egress=%q", joined)
	}
	// Metering correctness: exactly one settle for the served completion.
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("recorded events = %d, want 1 (transforms must not perturb billing)", n)
	}
}

func egressText(req adapter.ChatRequest) string {
	var b strings.Builder
	for _, m := range req.Messages {
		var s string
		if json.Unmarshal(m.Content, &s) == nil {
			b.WriteString(s + " ")
		}
	}
	return b.String()
}

// ── Web-search: configured seam grounds the prompt; the stub degrades clean (no fabrication) ──

type fakeWebSearch struct {
	q     core.WebSearchQuery
	hits  []core.WebSearchResult
	calls int
}

func (s *fakeWebSearch) Search(_ context.Context, q core.WebSearchQuery) (core.WebSearchResults, error) {
	s.q = q
	s.calls++
	return core.WebSearchResults{Results: s.hits}, nil
}

func TestWebSearch_ConfiguredSeamGroundsPrompt(t *testing.T) {
	f := metertest.New(t)
	seam := &fakeWebSearch{hits: []core.WebSearchResult{{Title: "Result A", URL: "https://a.example/x", Snippet: "GROUNDINGSNIPPET"}}}
	h := core.NewHandler(core.Config{
		Meter: f.Meter, Catalog: f.Catalog(t), WebSearch: seam,
		Now: func() time.Time { return time.Unix(1700000000, 0) },
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	body := `{"model":"` + metertest.DefaultModel + `","messages":[{"role":"user","content":"latest news please"}],"plugins":[{"id":"web","max_results":3}]}`
	resp := postChatBody(t, srv, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if seam.calls != 1 {
		t.Fatalf("seam calls = %d, want 1", seam.calls)
	}
	if seam.q.MaxResults != 3 {
		t.Errorf("seam query max_results = %d, want 3 (from plugin config)", seam.q.MaxResults)
	}
	if !strings.Contains(seam.q.Query, "latest news") {
		t.Errorf("seam query = %q, want the latest user message text", seam.q.Query)
	}
	// The real results must be injected as a grounding system message ahead of the user turn.
	last := f.Upstream.LastRequest()
	if len(last.Messages) < 2 || last.Messages[0].Role != "system" {
		t.Fatalf("no grounding system message prepended: %+v", last.Messages)
	}
	var groundText string
	_ = json.Unmarshal(last.Messages[0].Content, &groundText)
	if !strings.Contains(groundText, "GROUNDINGSNIPPET") || !strings.Contains(groundText, "https://a.example/x") {
		t.Fatalf("grounding message missing the seam's real results: %q", groundText)
	}
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("recorded events = %d, want 1 (web search must not perturb billing)", n)
	}
}

func TestWebSearch_StubDegradesClean(t *testing.T) {
	f := metertest.New(t)
	// The `:online` variant leaves req.Model as "gpt-x:online"; price the resolved endpoint's
	// composite key so the reservation estimate resolves off it (not the variant-suffixed id).
	f.Runtime.SetPrice(metertest.DefaultVendor+"|"+metertest.DefaultModel, featPrice)
	// No WebSearch seam configured → the degrade-clean not-configured stub.
	h := core.NewHandler(core.Config{Meter: f.Meter, Catalog: f.Catalog(t), Now: func() time.Time { return time.Unix(1700000000, 0) }})
	srv := httptest.NewServer(h)
	defer srv.Close()

	// `:online` variant enables web search; with no backend it must NOT fail and NOT fabricate.
	body := `{"model":"` + metertest.DefaultModel + `:online","messages":[{"role":"user","content":"what happened today"}]}`
	resp := postChatBody(t, srv, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (degrade clean, not an error)", resp.StatusCode)
	}
	// No grounding injected — the request reached egress unchanged (the single original message).
	last := f.Upstream.LastRequest()
	if len(last.Messages) != 1 || last.Messages[0].Role != "user" {
		t.Fatalf("stub must inject nothing; egress messages = %+v", last.Messages)
	}
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("recorded events = %d, want 1 (completion still served)", n)
	}
}
