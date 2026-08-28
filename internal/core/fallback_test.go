package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// fallback_test.go proves routing-engine outcome D: transparent fallback across a resolved
// candidate list on ONE reservation, with metering correctness held EXACTLY. It drives the
// REAL core handler over the linked metering seam (nothing mocked at the meter boundary),
// with FAKE adapter.Providers scripted to fail (429/500/conn-error/missing-cred/mid-stream)
// so each of the six invariants is exercised end-to-end, including under -race.

const fbModel = "acme/chat"

// fakeProvider is a scripted adapter.Provider that egresses NOWHERE — it returns a canned
// response, a canned error, or drives a scripted stream, so a test can force a precise
// fallback path without an HTTP upstream. It counts calls so a test can prove an endpoint was
// (or was NOT) reached. It meters nothing — a pure translator, like a production adapter.
type fakeProvider struct {
	vendor string
	price  adapter.Pricing
	// modelID is the model id this fake serves; empty defaults to fbModel (the shared
	// single-model fallback fixture). Outcome E's variant/auto tests set it to register
	// same-id multi-endpoint fixtures and distinct-id catalogs for the auto heuristic.
	modelID string
	// egress, when set, is the vendor-native wire id this fake declares on its Model.Egress
	// (freerouter-45f). It lets a test assert the router POSTs the wire id, not the catalog id.
	egress string
	// quant is the vendor-declared weight quantization for this endpoint (oracle
	// PublicEndpoint.quantization). Empty means unknown → the /endpoints surface emits null.
	quant string

	chatResp *adapter.ChatResponse
	chatErr  error

	// streamFn drives ChatStream when set; otherwise ChatStream mirrors chatResp/chatErr.
	streamFn func(sink func(adapter.ChatChunk) error) error

	calls int64 // atomic: how many times Chat/ChatStream was invoked

	mu       sync.Mutex // guards gotModel
	gotModel string     // the model id the router actually POSTed on the last Chat/ChatStream call
}

// wireModel returns the model id the router last sent to this provider at egress.
func (p *fakeProvider) wireModel() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gotModel
}

func (p *fakeProvider) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:         p.vendor,
		DisplayName:  p.vendor,
		Auth:         adapter.Auth{Scheme: "bearer"},
		OpenAICompat: adapter.OpenAICompat{ChatCompletionsPath: "/v1/chat/completions", Streaming: "sse"},
	}
}

func (p *fakeProvider) Models(context.Context) ([]adapter.Model, error) {
	id := p.modelID
	if id == "" {
		id = fbModel
	}
	return []adapter.Model{{
		ID:            id,
		CanonicalSlug: id,
		Egress:        p.egress, // "" ⇒ buildEndpoint defaults EgressModelID to ID
		Name:          id,
		ContextLength: 8192,
		Pricing:       p.price,
		Quantization:  p.quant,
	}}, nil
}

func (p *fakeProvider) Chat(_ context.Context, in adapter.ChatRequest) (adapter.ChatResponse, error) {
	atomic.AddInt64(&p.calls, 1)
	p.mu.Lock()
	p.gotModel = in.Model
	p.mu.Unlock()
	if p.chatErr != nil {
		return adapter.ChatResponse{}, p.chatErr
	}
	return *p.chatResp, nil
}

func (p *fakeProvider) ChatStream(_ context.Context, in adapter.ChatRequest, sink func(adapter.ChatChunk) error) error {
	atomic.AddInt64(&p.calls, 1)
	p.mu.Lock()
	p.gotModel = in.Model
	p.mu.Unlock()
	if p.streamFn != nil {
		return p.streamFn(sink)
	}
	if p.chatErr != nil {
		return p.chatErr
	}
	// Default: emit role + one content chunk + a terminal usage chunk.
	_ = sink(adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{Role: "assistant"}}}})
	_ = sink(adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{Content: "hello"}}}})
	if p.chatResp != nil && p.chatResp.Usage != nil {
		_ = sink(adapter.ChatChunk{Usage: p.chatResp.Usage})
	}
	return nil
}

func (p *fakeProvider) callCount() int64 { return atomic.LoadInt64(&p.calls) }

var _ adapter.Provider = (*fakeProvider)(nil)

// goodResp is a valid non-streaming completion reporting the given token counts.
func goodResp(pt, ct int) *adapter.ChatResponse {
	return &adapter.ChatResponse{
		ID:     "fake-cmpl",
		Object: "chat.completion",
		Model:  fbModel,
		Choices: []adapter.Choice{{
			Index:        0,
			Message:      adapter.Message{Role: "assistant", Content: adapter.TextContent("hello from fake")},
			FinishReason: "stop",
		}},
		Usage: &adapter.Usage{PromptTokens: pt, CompletionTokens: ct, TotalTokens: pt + ct},
	}
}

const (
	primaryVendor = "primary"
	backupVendor  = "backup"
	fbPromptTok   = 1000
	fbComplTok    = 500
)

var (
	primaryPrice = metering.Price{InputPerMTok: 1.0, OutputPerMTok: 2.0}   // cheap: 0.002 USD @ 1000/500
	backupPrice  = metering.Price{InputPerMTok: 10.0, OutputPerMTok: 20.0} // dear: 0.020 USD @ 1000/500
)

// fbEnv wires the linked seam's prices + credentials for a two-endpoint (primary, backup)
// catalog over the fixture's real meter, then builds a catalog with the two fakes registered.
// setCreds toggles whether each vendor has an operator credential (to exercise missing-cred).
func fbEnv(t *testing.T, f *metertest.Fixture, primaryCred, backupCred bool) {
	t.Helper()
	// Prices the meter settles against (composite endpoint keys + bare-model fallback).
	f.Runtime.SetPrice(fbModel, primaryPrice)
	f.Runtime.SetPrice(primaryVendor+"|"+fbModel, primaryPrice)
	f.Runtime.SetPrice(backupVendor+"|"+fbModel, backupPrice)
	if primaryCred {
		f.Runtime.SetOperatorCredential(primaryVendor, "sk-primary")
	}
	if backupCred {
		f.Runtime.SetOperatorCredential(backupVendor, "sk-backup")
	}
}

func fbCatalog(t *testing.T, providers ...adapter.Provider) *catalog.Catalog {
	t.Helper()
	c := catalog.New()
	for _, p := range providers {
		if err := c.Register(context.Background(), p); err != nil {
			t.Fatalf("register fake provider: %v", err)
		}
	}
	return c
}

func fbHandler(f *metertest.Fixture, cat *catalog.Catalog) http.Handler {
	return core.NewHandler(core.Config{
		Meter:   f.Meter,
		Catalog: cat,
		Now:     func() time.Time { return time.Unix(1700000000, 0) },
		NewID:   func() string { return "chatcmpl-test" },
	})
}

// fbBody is a request pinning the try-order so fallback is deterministic.
func fbBody(order []string, allowFallbacks *bool, stream bool, models []string) string {
	prov := map[string]any{"order": order}
	if allowFallbacks != nil {
		prov["allow_fallbacks"] = *allowFallbacks
	}
	req := map[string]any{
		"model":    fbModel,
		"messages": []map[string]any{{"role": "user", "content": "hello nested metered world"}},
		"provider": prov,
	}
	if stream {
		req["stream"] = true
	}
	if models != nil {
		req["models"] = models
	}
	b, _ := json.Marshal(req)
	return string(b)
}

func fbPost(t *testing.T, srv *httptest.Server, body string) *http.Response {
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

func costUSD(p metering.Price) float64 { return p.CostUSD(fbPromptTok, fbComplTok, 0, 0) }

// ── Invariant #1 + #3: exactly one settle, against the endpoint that ACTUALLY served ──────

// TestFallback_PrimaryFails_SettlesBackup: primary 429s, backup serves. Exactly ONE ledger
// debit, at BACKUP's composite price, tagged with backup's vendor — no double-charge, and the
// settled vendor|modelID is the endpoint that served (invariants #1 and #3).
func TestFallback_PrimaryFails_SettlesBackup(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, price: adapter.Pricing{Prompt: "0.000001", Completion: "0.000002"},
		chatErr: adapter.NewProviderError(primaryVendor, http.StatusTooManyRequests, errors.New("rate limited"))}
	backup := &fakeProvider{vendor: backupVendor, price: adapter.Pricing{Prompt: "0.00001", Completion: "0.00002"},
		chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)

	start := f.TerminusBalanceMicro(t)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	resp := fbPost(t, srv, fbBody([]string{primaryVendor, backupVendor}, nil, false, nil))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (backup served)", resp.StatusCode)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	usage, _ := out["usage"].(map[string]any)
	if usage == nil {
		t.Fatal("no usage envelope")
	}
	wantCost := costUSD(backupPrice)
	if usage["cost"] != wantCost {
		t.Fatalf("usage.cost = %v, want %v (backup's price, not primary's)", usage["cost"], wantCost)
	}

	if primary.callCount() != 1 || backup.callCount() != 1 {
		t.Fatalf("calls: primary=%d backup=%d, want 1/1 (primary tried then backup served)", primary.callCount(), backup.callCount())
	}
	// Exactly ONE settle (no double-charge), tagged with the SERVED vendor + its price.
	events := f.Runtime.RecordedEvents()
	if len(events) != 1 {
		t.Fatalf("recorded events = %d, want exactly 1 (no double-charge)", len(events))
	}
	if events[0].Provider != backupVendor {
		t.Fatalf("settled provider = %q, want %q (the endpoint that served)", events[0].Provider, backupVendor)
	}
	if events[0].CostUSD != wantCost {
		t.Fatalf("settled cost = %v, want %v (backup composite price)", events[0].CostUSD, wantCost)
	}
	// The wallet moved by EXACTLY backup's cost — one endpoint's price, once.
	wantMicro := int64(wantCost * 1_000_000)
	if got := start - f.TerminusBalanceMicro(t); got != wantMicro {
		t.Fatalf("wallet delta = %d micro, want %d (exactly one settle at backup price)", got, wantMicro)
	}
}

// TestFallback_PrimarySucceeds_SettlesPrimary is the mirror: with the SAME order, when the
// primary serves it settles PRIMARY's price+vendor — proving the settle tracks the actual
// winner, not a fixed candidate (invariant #3).
func TestFallback_PrimarySucceeds_SettlesPrimary(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)

	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()
	resp := fbPost(t, srv, fbBody([]string{primaryVendor, backupVendor}, nil, false, nil))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if primary.callCount() != 1 || backup.callCount() != 0 {
		t.Fatalf("calls: primary=%d backup=%d, want 1/0 (primary served, backup untouched)", primary.callCount(), backup.callCount())
	}
	events := f.Runtime.RecordedEvents()
	if len(events) != 1 || events[0].Provider != primaryVendor || events[0].CostUSD != costUSD(primaryPrice) {
		t.Fatalf("settled = %+v, want one event vendor=%q cost=%v", events, primaryVendor, costUSD(primaryPrice))
	}
}

// ── Invariant #2: exhaustion leaves the wallet at its exact pre-request balance (full release)

// TestFallback_AllFail_FullReleaseNoLeak: every candidate fails (429 then 500). The request is
// a 502 "all providers failed", NOTHING is metered, and the wallet is byte-for-byte its
// pre-request balance — the single reservation was released exactly once, no hold leaked.
func TestFallback_AllFail_FullReleaseNoLeak(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatErr: adapter.NewProviderError(primaryVendor, 429, errors.New("rate limited"))}
	backup := &fakeProvider{vendor: backupVendor, chatErr: adapter.NewProviderError(backupVendor, 500, errors.New("server error"))}
	cat := fbCatalog(t, primary, backup)

	start := f.TerminusBalanceMicro(t)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	resp := fbPost(t, srv, fbBody([]string{primaryVendor, backupVendor}, nil, false, nil))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (all providers failed)", resp.StatusCode)
	}
	if primary.callCount() != 1 || backup.callCount() != 1 {
		t.Fatalf("calls: primary=%d backup=%d, want 1/1 (both tried)", primary.callCount(), backup.callCount())
	}
	if n := len(f.Runtime.RecordedEvents()); n != 0 {
		t.Fatalf("recorded events = %d, want 0 (nothing served)", n)
	}
	if end := f.TerminusBalanceMicro(t); end != start {
		t.Fatalf("wallet = %d, want %d (full release, no leak)", end, start)
	}
}

// ── Invariant #4: our-meter 402 (depleted) surfaces immediately, never masked by fallback ──

// TestFallback_402NeverMasked: a wallet too small to reserve returns 402 BEFORE the loop —
// NO candidate is ever egressed, even though fallbacks exist, and nothing is metered.
func TestFallback_402NeverMasked(t *testing.T) {
	f := metertest.New(t, metertest.WithRootBalanceMicro(10)) // below even a few-word estimate
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)

	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()
	resp := fbPost(t, srv, fbBody([]string{primaryVendor, backupVendor}, nil, false, nil))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402 (depleted, surfaced immediately)", resp.StatusCode)
	}
	if primary.callCount() != 0 || backup.callCount() != 0 {
		t.Fatalf("calls: primary=%d backup=%d, want 0/0 (402 before any egress)", primary.callCount(), backup.callCount())
	}
	if n := len(f.Runtime.RecordedEvents()); n != 0 {
		t.Fatalf("recorded events = %d, want 0", n)
	}
}

// ── shouldFallback table: missing-cred falls back; client-400 does not; allow_fallbacks:false

// TestFallback_MissingCredential_FallsBack: primary has no operator credential; the router
// skips it (no egress) and serves backup. Missing credential is fallbackable (§3.2).
func TestFallback_MissingCredential_FallsBack(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, false, true) // primary cred ABSENT
	primary := &fakeProvider{vendor: primaryVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)

	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()
	resp := fbPost(t, srv, fbBody([]string{primaryVendor, backupVendor}, nil, false, nil))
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
	if len(events) != 1 || events[0].Provider != backupVendor {
		t.Fatalf("settled = %+v, want one event vendor=%q", events, backupVendor)
	}
}

// TestFallback_ClientError400_NoFallback: a provider 400 (client-class) is terminal — the
// router does NOT try the next candidate and surfaces the failure; nothing is metered.
func TestFallback_ClientError400_NoFallback(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatErr: adapter.NewProviderError(primaryVendor, http.StatusBadRequest, errors.New("bad request"))}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)

	start := f.TerminusBalanceMicro(t)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()
	resp := fbPost(t, srv, fbBody([]string{primaryVendor, backupVendor}, nil, false, nil))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (terminal provider error, surfaced)", resp.StatusCode)
	}
	if backup.callCount() != 0 {
		t.Fatalf("backup calls = %d, want 0 (client-400 is terminal, no fallback)", backup.callCount())
	}
	if n := len(f.Runtime.RecordedEvents()); n != 0 {
		t.Fatalf("recorded events = %d, want 0", n)
	}
	if end := f.TerminusBalanceMicro(t); end != start {
		t.Fatalf("wallet = %d, want %d (full release)", end, start)
	}
}

// TestFallback_Disabled_SurfacesFirstError: allow_fallbacks:false tries only the primary and
// surfaces ITS error, never touching backup — even for an otherwise-fallbackable 500.
func TestFallback_Disabled_SurfacesFirstError(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatErr: adapter.NewProviderError(primaryVendor, 500, errors.New("server error"))}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)

	no := false
	start := f.TerminusBalanceMicro(t)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()
	resp := fbPost(t, srv, fbBody([]string{primaryVendor, backupVendor}, &no, false, nil))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	if backup.callCount() != 0 {
		t.Fatalf("backup calls = %d, want 0 (allow_fallbacks:false)", backup.callCount())
	}
	if n := len(f.Runtime.RecordedEvents()); n != 0 {
		t.Fatalf("events = %d, want 0", n)
	}
	if end := f.TerminusBalanceMicro(t); end != start {
		t.Fatalf("wallet = %d, want %d (full release)", end, start)
	}
}

// ── Invariant #5: egress stays reservation-gated even under fallback ───────────────────────

// TestFallback_StillReservationGated proves the fallback loop never reaches a provider when
// Reserve fails — the SAME structural gate (openEgress requires the opaque reservation) holds
// across every candidate, so no fallback path can smuggle an un-metered egress.
func TestFallback_StillReservationGated(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)

	h := core.NewHandler(core.Config{Meter: reserveFailMeter{Meter: f.Meter}, Catalog: cat})
	srv := httptest.NewServer(h)
	defer srv.Close()
	resp := fbPost(t, srv, fbBody([]string{primaryVendor, backupVendor}, nil, false, nil))
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("status = 200, want non-OK when Reserve fails")
	}
	if primary.callCount() != 0 || backup.callCount() != 0 {
		t.Fatalf("calls: primary=%d backup=%d, want 0/0 (no egress without a reservation, even with fallback)", primary.callCount(), backup.callCount())
	}
}

// ── models[] fallback works for free (verify) ──────────────────────────────────────────────

// TestModelsArrayFallback: the primary model id has no endpoint, but req.models carries one
// that does — the resolver's model-partition ordering makes models[] fallback work with no
// extra code in outcome D (RouteSpec.Models = [req.Model] ++ req.Models).
func TestModelsArrayFallback(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, backup)

	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	// model is an UNKNOWN id; models[] names the served one. No provider.order needed.
	body := `{"model":"nonexistent/model","messages":[{"role":"user","content":"hi there world"}],"models":["` + fbModel + `"]}`
	resp := fbPost(t, srv, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (served via models[] fallback)", resp.StatusCode)
	}
	if backup.callCount() != 1 {
		t.Fatalf("backup calls = %d, want 1", backup.callCount())
	}
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("events = %d, want 1", n)
	}
}

// ── Invariant #6: stream cutoff — pre-content fallback vs post-flush commitment ─────────────

// streamFailBeforeContent emits only a role delta, then fails — zero CONTENT reached the
// client, so the attempt is still fallbackable (§3.3).
func streamFailBeforeContent(vendor string, status int) func(sink func(adapter.ChatChunk) error) error {
	return func(sink func(adapter.ChatChunk) error) error {
		_ = sink(adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{Role: "assistant"}}}})
		return adapter.NewProviderError(vendor, status, fmt.Errorf("upstream %d before content", status))
	}
}

// streamContentThenFail emits a role + a CONTENT chunk (committing the stream), then fails
// with NO usage reported — the router must NOT fall back and must release (nothing to bill).
func streamContentThenFail(vendor string) func(sink func(adapter.ChatChunk) error) error {
	return func(sink func(adapter.ChatChunk) error) error {
		_ = sink(adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{Role: "assistant"}}}})
		_ = sink(adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{Content: "partial "}}}})
		return adapter.NewProviderError(vendor, 500, errors.New("died mid-stream"))
	}
}

// TestStreamFallback_BeforeContent: primary's stream dies before any content, so the router
// re-routes to backup on the SAME reservation; backup streams content + usage and settles
// exactly once, at backup's price — the client sees a clean stream from backup.
func TestStreamFallback_BeforeContent(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, streamFn: streamFailBeforeContent(primaryVendor, 503)}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)} // default stream emits content+usage
	cat := fbCatalog(t, primary, backup)

	start := f.TerminusBalanceMicro(t)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()
	resp := fbPost(t, srv, fbBody([]string{primaryVendor, backupVendor}, nil, true, nil))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	chunks := readSSEChunks(t, resp.Body)
	var final *core.ChatCompletionChunk
	sawContent := false
	for i := range chunks {
		if chunks[i].Usage != nil {
			final = &chunks[i]
		}
		for _, ch := range chunks[i].Choices {
			if ch.Delta.Content != "" {
				sawContent = true
			}
		}
	}
	if !sawContent {
		t.Fatal("client saw no content after before-content fallback")
	}
	if final == nil {
		t.Fatal("no terminal usage chunk")
	}
	if final.Usage.Cost != costUSD(backupPrice) {
		t.Fatalf("settled cost = %v, want %v (backup)", final.Usage.Cost, costUSD(backupPrice))
	}
	if primary.callCount() != 1 || backup.callCount() != 1 {
		t.Fatalf("calls: primary=%d backup=%d, want 1/1", primary.callCount(), backup.callCount())
	}
	events := f.Runtime.RecordedEvents()
	if len(events) != 1 || events[0].Provider != backupVendor {
		t.Fatalf("settled = %+v, want one event vendor=%q", events, backupVendor)
	}
	wantMicro := int64(costUSD(backupPrice) * 1_000_000)
	if got := start - f.TerminusBalanceMicro(t); got != wantMicro {
		t.Fatalf("wallet delta = %d, want %d (one settle at backup price)", got, wantMicro)
	}
}

// TestStreamFallback_AfterContentCommits: primary flushes a content chunk THEN dies with no
// usage. The stream is committed — the router must NOT fall back to backup, must release the
// reservation (nothing billed), and close [DONE]. Wallet returns to pre-request balance.
func TestStreamFallback_AfterContentCommits(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, streamFn: streamContentThenFail(primaryVendor)}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)

	start := f.TerminusBalanceMicro(t)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()
	resp := fbPost(t, srv, fbBody([]string{primaryVendor, backupVendor}, nil, true, nil))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (SSE already committed)", resp.StatusCode)
	}
	chunks := readSSEChunks(t, resp.Body)
	sawPartial := false
	for i := range chunks {
		for _, ch := range chunks[i].Choices {
			if strings.Contains(ch.Delta.Content, "partial") {
				sawPartial = true
			}
		}
		if chunks[i].Usage != nil {
			t.Fatal("a terminal settled-usage chunk was emitted; want release (no usage) after mid-stream commit")
		}
	}
	if !sawPartial {
		t.Fatal("client never saw the committed partial content")
	}
	if backup.callCount() != 0 {
		t.Fatalf("backup calls = %d, want 0 (no fallback after first content flush)", backup.callCount())
	}
	if n := len(f.Runtime.RecordedEvents()); n != 0 {
		t.Fatalf("events = %d, want 0 (released, nothing billed)", n)
	}
	if end := f.TerminusBalanceMicro(t); end != start {
		t.Fatalf("wallet = %d, want %d (full release after committed-but-unbilled stream)", end, start)
	}
}
