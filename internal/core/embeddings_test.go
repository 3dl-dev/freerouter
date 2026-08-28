package core_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// embeddings_test.go proves the metered embeddings path (POST /embeddings): it reuses the SAME
// reserve→settle seam as chat (billed by INPUT tokens), returns the oracle embeddings shape,
// serves a clean 404 when a model's vendor lacks the embeddings capability, and stays
// un-bypassable (no egress without a reservation) — the same C-6 guarantee as chat.

const embModel = "BAAI/bge-test"
const embVendor = "fakeembed"

var embPrice = metering.Price{InputPerMTok: 10.0} // 8 input tokens -> 0.00008 USD

// fakeEmbedProvider is an adapter.Provider that ALSO implements adapter.EmbeddingsProvider. Chat
// is never reached in these tests; Embeddings returns a scripted vector + usage and counts calls.
type fakeEmbedProvider struct {
	vendor  string
	modelID string
	price   adapter.Pricing
	resp    *adapter.EmbeddingsResponse
	err     error
	calls   int64
}

func (p *fakeEmbedProvider) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:         p.vendor,
		DisplayName:  p.vendor,
		Auth:         adapter.Auth{Scheme: "bearer"},
		OpenAICompat: adapter.OpenAICompat{ChatCompletionsPath: "/v1/chat/completions", Streaming: "sse"},
	}
}

func (p *fakeEmbedProvider) Models(context.Context) ([]adapter.Model, error) {
	return []adapter.Model{{
		ID:            p.modelID,
		CanonicalSlug: p.modelID,
		Name:          p.modelID,
		ContextLength: 512,
		Pricing:       p.price,
	}}, nil
}

func (p *fakeEmbedProvider) Chat(context.Context, adapter.ChatRequest) (adapter.ChatResponse, error) {
	return adapter.ChatResponse{}, adapter.NewProviderError(p.vendor, http.StatusBadRequest, nil)
}

func (p *fakeEmbedProvider) ChatStream(context.Context, adapter.ChatRequest, func(adapter.ChatChunk) error) error {
	return adapter.NewProviderError(p.vendor, http.StatusBadRequest, nil)
}

func (p *fakeEmbedProvider) Embeddings(_ context.Context, _ adapter.EmbeddingsRequest) (adapter.EmbeddingsResponse, error) {
	atomic.AddInt64(&p.calls, 1)
	if p.err != nil {
		return adapter.EmbeddingsResponse{}, p.err
	}
	return *p.resp, nil
}

func (p *fakeEmbedProvider) callCount() int64 { return atomic.LoadInt64(&p.calls) }

var _ adapter.Provider = (*fakeEmbedProvider)(nil)
var _ adapter.EmbeddingsProvider = (*fakeEmbedProvider)(nil)

func embResp(promptTokens int) *adapter.EmbeddingsResponse {
	return &adapter.EmbeddingsResponse{
		Object: "list",
		Model:  embModel,
		Data: []adapter.Embedding{{
			Object:    "embedding",
			Index:     0,
			Embedding: json.RawMessage(`[0.0023064255,-0.009327292,0.015797347]`),
		}},
		Usage: &adapter.Usage{PromptTokens: promptTokens, TotalTokens: promptTokens},
	}
}

func embHandler(f *metertest.Fixture, cat *catalog.Catalog) http.Handler {
	return core.NewHandler(core.Config{
		Meter:   f.Meter,
		Catalog: cat,
		Now:     func() time.Time { return time.Unix(1700000000, 0) },
		NewID:   func() string { return "embd-test" },
	})
}

func embPost(t *testing.T, srv *httptest.Server, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/embeddings", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	return resp
}

// TestEmbeddings_MeteredByInputTokens: an embeddings request routes to the capable endpoint,
// returns the oracle list/embedding shape, and is metered EXACTLY once by INPUT tokens (the
// wallet moves by input-token cost; no completion tokens are billed).
func TestEmbeddings_MeteredByInputTokens(t *testing.T) {
	f := metertest.New(t)
	f.Runtime.SetPrice(embModel, embPrice)
	f.Runtime.SetPrice(embVendor+"|"+embModel, embPrice)
	f.Runtime.SetOperatorCredential(embVendor, "sk-embed")

	prov := &fakeEmbedProvider{vendor: embVendor, modelID: embModel, resp: embResp(8)}
	cat := catalog.New()
	if err := cat.Register(context.Background(), prov); err != nil {
		t.Fatalf("register: %v", err)
	}

	start := f.TerminusBalanceMicro(t)
	srv := httptest.NewServer(embHandler(f, cat))
	defer srv.Close()

	resp := embPost(t, srv, `{"model":"`+embModel+`","input":"the quick brown fox jumps over the lazy dog"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["object"] != "list" {
		t.Fatalf("object = %v, want list", out["object"])
	}
	if out["model"] != embModel {
		t.Fatalf("model = %v, want %s", out["model"], embModel)
	}
	data, _ := out["data"].([]any)
	if len(data) != 1 {
		t.Fatalf("data len = %d, want 1", len(data))
	}
	d0, _ := data[0].(map[string]any)
	if d0["object"] != "embedding" {
		t.Fatalf("data[0].object = %v, want embedding", d0["object"])
	}
	if _, ok := d0["embedding"].([]any); !ok {
		t.Fatalf("data[0].embedding is not an array: %T", d0["embedding"])
	}
	usage, _ := out["usage"].(map[string]any)
	if usage == nil {
		t.Fatal("no usage")
	}
	wantCost := embPrice.CostUSD(8, 0, 0, 0)
	if usage["cost"] != wantCost {
		t.Fatalf("usage.cost = %v, want %v (8 input tokens, no completion)", usage["cost"], wantCost)
	}
	if usage["prompt_tokens"] != float64(8) {
		t.Fatalf("usage.prompt_tokens = %v, want 8", usage["prompt_tokens"])
	}
	if _, hasCompletion := usage["completion_tokens"]; hasCompletion {
		t.Fatal("embeddings usage must not carry completion_tokens")
	}

	if prov.callCount() != 1 {
		t.Fatalf("embeddings calls = %d, want 1", prov.callCount())
	}
	events := f.Runtime.RecordedEvents()
	if len(events) != 1 {
		t.Fatalf("recorded events = %d, want exactly 1", len(events))
	}
	if events[0].Provider != embVendor || events[0].InputTokens != 8 || events[0].OutputTokens != 0 {
		t.Fatalf("event = %+v, want vendor=%s input=8 output=0", events[0], embVendor)
	}
	wantMicro := int64(wantCost * 1_000_000)
	if got := start - f.TerminusBalanceMicro(t); got != wantMicro {
		t.Fatalf("wallet delta = %d micro, want %d (one settle at input price)", got, wantMicro)
	}
}

// TestEmbeddings_NonEmbeddingModel_CleanError: a model whose vendor does NOT implement the
// embeddings capability is a clean 404 with NOTHING metered (no reservation, no egress).
func TestEmbeddings_NonEmbeddingModel_CleanError(t *testing.T) {
	f := metertest.New(t)
	// A plain (chat-only) fakeProvider under fbModel — no embeddings capability.
	plain := &fakeProvider{vendor: "chatonly", modelID: fbModel, chatResp: goodResp(1, 1)}
	cat := fbCatalog(t, plain)

	start := f.TerminusBalanceMicro(t)
	srv := httptest.NewServer(embHandler(f, cat))
	defer srv.Close()

	resp := embPost(t, srv, `{"model":"`+fbModel+`","input":"hello"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (model does not support embeddings)", resp.StatusCode)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if errObj, _ := out["error"].(map[string]any); errObj == nil || !strings.Contains(errObj["message"].(string), "does not support embeddings") {
		t.Fatalf("error message = %v, want 'does not support embeddings'", out["error"])
	}
	if n := len(f.Runtime.RecordedEvents()); n != 0 {
		t.Fatalf("events = %d, want 0 (nothing metered)", n)
	}
	if end := f.TerminusBalanceMicro(t); end != start {
		t.Fatalf("wallet moved (%d -> %d); want unchanged (no reservation taken)", start, end)
	}
}

// TestEmbeddings_UnknownModel_404: a model absent from the catalog is a clean 404.
func TestEmbeddings_UnknownModel_404(t *testing.T) {
	f := metertest.New(t)
	cat := catalog.New()
	srv := httptest.NewServer(embHandler(f, cat))
	defer srv.Close()

	resp := embPost(t, srv, `{"model":"nope/unknown","input":"hi"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (unknown model)", resp.StatusCode)
	}
}

// TestEmbeddings_Unbypassable_NoEgressWithoutReserve: when Reserve fails, the embeddings egress
// is NEVER reached — the same structural gate (openEgress needs the opaque reservation) holds.
func TestEmbeddings_Unbypassable_NoEgressWithoutReserve(t *testing.T) {
	f := metertest.New(t)
	f.Runtime.SetPrice(embModel, embPrice)
	f.Runtime.SetPrice(embVendor+"|"+embModel, embPrice)
	f.Runtime.SetOperatorCredential(embVendor, "sk-embed")

	prov := &fakeEmbedProvider{vendor: embVendor, modelID: embModel, resp: embResp(8)}
	cat := catalog.New()
	if err := cat.Register(context.Background(), prov); err != nil {
		t.Fatalf("register: %v", err)
	}

	h := core.NewHandler(core.Config{Meter: reserveFailMeter{Meter: f.Meter}, Catalog: cat})
	srv := httptest.NewServer(h)
	defer srv.Close()

	resp := embPost(t, srv, `{"model":"`+embModel+`","input":"hello"}`)
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("status = 200, want non-OK when Reserve fails")
	}
	if prov.callCount() != 0 {
		t.Fatalf("embeddings calls = %d, want 0 (no egress without a reservation)", prov.callCount())
	}
}

// TestEmbeddings_MissingCredential_FallsBack: primary embeddings vendor has no operator
// credential; the router skips it and serves the backup, settling exactly once at the backup.
func TestEmbeddings_MissingCredential_FallsBack(t *testing.T) {
	f := metertest.New(t)
	const backupVendor2 = "fakeembed2"
	f.Runtime.SetPrice(embModel, embPrice)
	f.Runtime.SetPrice(embVendor+"|"+embModel, embPrice)
	f.Runtime.SetPrice(backupVendor2+"|"+embModel, embPrice)
	// Only the BACKUP has a credential.
	f.Runtime.SetOperatorCredential(backupVendor2, "sk-embed-backup")

	primary := &fakeEmbedProvider{vendor: embVendor, modelID: embModel, resp: embResp(8)}
	backup := &fakeEmbedProvider{vendor: backupVendor2, modelID: embModel, resp: embResp(8)}
	cat := catalog.New()
	for _, p := range []adapter.Provider{primary, backup} {
		if err := cat.Register(context.Background(), p); err != nil {
			t.Fatalf("register: %v", err)
		}
	}

	// Pin try-order so the credential-less primary is first.
	srv := httptest.NewServer(embHandler(f, cat))
	defer srv.Close()
	resp := embPost(t, srv, `{"model":"`+embModel+`","input":"hello world","provider":{"order":["`+embVendor+`","`+backupVendor2+`"]}}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (backup served after primary cred missing)", resp.StatusCode)
	}
	if primary.callCount() != 0 {
		t.Fatalf("primary calls = %d, want 0 (cred missing → never egressed)", primary.callCount())
	}
	if backup.callCount() != 1 {
		t.Fatalf("backup calls = %d, want 1", backup.callCount())
	}
	events := f.Runtime.RecordedEvents()
	if len(events) != 1 || events[0].Provider != backupVendor2 {
		t.Fatalf("settled = %+v, want one event vendor=%s", events, backupVendor2)
	}
}
