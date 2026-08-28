package core_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/core"
	frmeter "github.com/3dl-dev/freerouter/internal/meter"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// imageOnlyProvider is a minimal adapter.Provider that serves ONE non-chat (image-output) model.
// Its Chat/ChatStream deliberately error: if the router's pre-reserve non-chat guard ever
// regresses, egress would be attempted and surface as a 502 — which this test asserts against.
type imageOnlyProvider struct{ model string }

func (imageOnlyProvider) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:         "imagevendor",
		DisplayName:  "Image Vendor",
		BaseURL:      "http://127.0.0.1:0",
		Auth:         adapter.Auth{Scheme: "bearer"},
		OpenAICompat: adapter.OpenAICompat{ChatCompletionsPath: "/v1/chat/completions", Streaming: "sse"},
	}
}
func (p imageOnlyProvider) Models(context.Context) ([]adapter.Model, error) {
	return []adapter.Model{{
		ID:            p.model,
		CanonicalSlug: p.model,
		Name:          p.model,
		ContextLength: 8192,
		Architecture:  adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"image"}},
		Pricing:       adapter.Pricing{Prompt: "0.000001", Completion: "0.000001"},
		TopProvider:   adapter.TopProvider{ContextLength: 8192},
	}}, nil
}
func (imageOnlyProvider) Chat(context.Context, adapter.ChatRequest) (adapter.ChatResponse, error) {
	return adapter.ChatResponse{}, errors.New("imagevendor: chat must never be called for an image model")
}
func (imageOnlyProvider) ChatStream(context.Context, adapter.ChatRequest, func(adapter.ChatChunk) error) error {
	return errors.New("imagevendor: chatstream must never be called for an image model")
}

// TestNonChatModelRejectedBeforeEgress proves the router returns a clean 400 (not an opaque 502)
// when a DIRECT chat request names a non-chat model, WITHOUT reserving or egressing — the
// follow-up to the modality classification fix. The wallet is fully funded, so a regression that
// dropped the guard would egress and 502 (or 500), never 400.
func TestNonChatModelRejectedBeforeEgress(t *testing.T) {
	const imageModel = "black-forest/flux-test"
	f := metertest.New(t) // funded by default → a missing guard would egress, not 402
	cat := f.Catalog(t)
	if err := cat.Register(context.Background(), imageOnlyProvider{model: imageModel}); err != nil {
		t.Fatalf("register image provider: %v", err)
	}
	h := core.NewHandler(core.Config{
		Meter:   f.Meter,
		Catalog: cat,
		Now:     func() time.Time { return time.Unix(1700000000, 0) },
		NewID:   func() string { return "chatcmpl-test" },
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	body := `{"model":"` + imageModel + `","messages":[{"role":"user","content":"hi"}]}`
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (clean non-chat rejection, not a 502)", resp.StatusCode)
	}
	raw, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(raw), "image") || !strings.Contains(string(raw), "not a chat model") {
		t.Errorf("body = %s, want it to name the image modality + 'not a chat model'", strings.TrimSpace(string(raw)))
	}
	if f.Upstream.Calls() != 0 {
		t.Fatalf("upstream calls = %d, want 0 (rejected before egress)", f.Upstream.Calls())
	}
	if f.RecordedEventCount() != 0 {
		t.Fatalf("recorded events = %d, want 0 (no reservation taken)", f.RecordedEventCount())
	}
}

// meteredHandler wires the REAL core handler over the fixture's linked meter + a catalog
// whose provider egresses to the fixture's mock upstream, and wires the ADAPTER's declared
// LIST PRICE into the meter's price source (DoD #4) so settled cost is the real catalog
// price rather than a test literal. Returns the handler and the price the meter settles on.
func meteredHandler(t *testing.T, f *metertest.Fixture) (http.Handler, metering.Price) {
	t.Helper()
	cat := f.Catalog(t)
	price, ok := cat.PriceSource().Price(f.Model)
	if !ok {
		t.Fatalf("catalog has no price for %q", f.Model)
	}
	// Wire the adapter list price (via the catalog PriceSource) into the linked meter, so
	// the number the meter settles against ORIGINATES from the adapter, not a StaticPrices literal.
	f.Runtime.SetPrice(f.Model, price)

	h := core.NewHandler(core.Config{
		Meter:   f.Meter,
		Catalog: cat,
		Now:     func() time.Time { return time.Unix(1700000000, 0) },
		NewID:   func() string { return "chatcmpl-test" },
	})
	return h, price
}

func streamBody(model string) string {
	return `{"model":"` + model + `","messages":[{"role":"user","content":"hello nested metered world"}],"stream":true}`
}

// readSSEChunks reads an SSE body into its decoded chunk objects (excluding [DONE]).
func readSSEChunks(t *testing.T, body io.Reader) []core.ChatCompletionChunk {
	t.Helper()
	var chunks []core.ChatCompletionChunk
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			continue
		}
		var c core.ChatCompletionChunk
		if err := json.Unmarshal([]byte(payload), &c); err != nil {
			t.Fatalf("decode SSE chunk %q: %v", payload, err)
		}
		chunks = append(chunks, c)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan SSE: %v", err)
	}
	return chunks
}

// TestMeteredStreamLandsInLinkedLedger is the ground-source DoD (#1/#5, streaming): a real
// chat POSTed to /chat/completions as the nested leaf tenant routes to the mock upstream,
// streams SSE back, and the request lands in the tenant's LINKED ledger with matching
// tokens/cost. Nothing is mocked at the meter or provider boundary.
func TestMeteredStreamLandsInLinkedLedger(t *testing.T) {
	f := metertest.New(t)
	h, price := meteredHandler(t, f)
	srv := httptest.NewServer(h)
	defer srv.Close()

	const start = metertest.DefaultRootBalanceMicro
	pt, ct := f.Upstream.PromptTokens, f.Upstream.CompletionTokens

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(streamBody(f.Model)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	chunks := readSSEChunks(t, resp.Body)
	if len(chunks) == 0 {
		t.Fatal("no SSE chunks received")
	}

	// A role delta opened the stream, content deltas carried the reply, and the TERMINAL
	// chunk carries the seam-settled usage envelope with cost + is_byok.
	var sawRole, sawContent bool
	var final *core.ChatCompletionChunk
	for i := range chunks {
		c := chunks[i]
		if c.Usage != nil {
			final = &chunks[i]
			continue
		}
		for _, ch := range c.Choices {
			if ch.Delta.Role == "assistant" {
				sawRole = true
			}
			if ch.Delta.Content != "" {
				sawContent = true
			}
		}
	}
	if !sawRole || !sawContent {
		t.Fatalf("stream missing role/content deltas (role=%v content=%v)", sawRole, sawContent)
	}
	if final == nil {
		t.Fatal("stream missing terminal usage chunk with settled cost/is_byok")
	}
	if final.Usage.PromptTokens != pt || final.Usage.CompletionTokens != ct {
		t.Fatalf("final usage tokens = %d/%d, want %d/%d", final.Usage.PromptTokens, final.Usage.CompletionTokens, pt, ct)
	}
	wantCostUSD := price.CostUSD(pt, ct, 0, 0)
	if final.Usage.Cost != wantCostUSD {
		t.Fatalf("final usage cost = %v, want %v (catalog list price)", final.Usage.Cost, wantCostUSD)
	}
	if final.Usage.IsBYOK {
		t.Fatal("is_byok = true, want false (operator-root custody)")
	}

	// The mock provider actually served the call and SAW the operator credential — proof
	// custody materialized only at egress and rode out on the wire.
	if f.Upstream.Calls() != 1 {
		t.Fatalf("upstream calls = %d, want 1", f.Upstream.Calls())
	}
	if got := f.Upstream.LastAuthorization(); got != "Bearer "+metertest.OperatorSecret {
		t.Fatalf("upstream Authorization = %q, want operator bearer", got)
	}

	// Lands in the LINKED ledger: exactly one recorded event, tokens match, and the nested
	// sub-wallet debited by exactly the catalog-priced cost.
	if f.RecordedEventCount() != 1 {
		t.Fatalf("recorded events = %d, want 1", f.RecordedEventCount())
	}
	ev := f.Runtime.Recorder.Events()[0]
	if ev.AccountID != "dev-1" || ev.InputTokens != pt || ev.OutputTokens != ct {
		t.Fatalf("ledger event = %+v, want dev-1 with %d/%d tokens", ev, pt, ct)
	}
	wantCostMicro := int64(wantCostUSD * 1_000_000)
	tenant, err := f.Meter.Resolve(context.Background(), metertest.DevKey)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	bal := f.Balance(t, tenant)
	if bal.BillingAccountID != "op-root" || bal.BalanceMicro != start-wantCostMicro {
		t.Fatalf("terminus balance = %+v, want op-root at %d", bal, start-wantCostMicro)
	}
}

// TestMeteredStreamRelaysToolCallDeltas is the ground-source DoD for freerouter-832: a real
// streamed /chat/completions where the (mock) upstream emits a STREAMED assistant tool-call
// turn as `delta.tool_calls` array-of-partials fragments across SSE chunks. The test proves
// the client receives those tool_calls deltas INTACT and IN ORDER, then the terminal
// settled-usage chunk + [DONE], and that the request still meters exactly one event. Nothing
// is mocked at the meter or provider boundary — the fragments travel provider → adapter →
// core → client unchanged (the client re-assembles them, as with OpenRouter).
func TestMeteredStreamRelaysToolCallDeltas(t *testing.T) {
	f := metertest.New(t)

	// A realistic OpenAI streamed tool call: opening fragment names the function, later
	// fragments stream the JSON arguments in pieces for the client to concatenate.
	fragments := []json.RawMessage{
		json.RawMessage(`[{"index":0,"id":"call_abc123","type":"function","function":{"name":"get_weather","arguments":""}}]`),
		json.RawMessage(`[{"index":0,"function":{"arguments":"{\"location\":\"San"}}]`),
		json.RawMessage(`[{"index":0,"function":{"arguments":" Francisco\"}"}}]`),
	}
	f.Upstream.ToolCallDeltas = fragments

	h, price := meteredHandler(t, f)
	srv := httptest.NewServer(h)
	defer srv.Close()

	pt, ct := f.Upstream.PromptTokens, f.Upstream.CompletionTokens

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(streamBody(f.Model)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if ctHdr := resp.Header.Get("Content-Type"); ctHdr != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ctHdr)
	}

	chunks := readSSEChunks(t, resp.Body)
	if len(chunks) == 0 {
		t.Fatal("no SSE chunks received")
	}

	// Collect, IN ORDER, every tool_calls delta the client saw, and locate the terminal
	// settled-usage chunk. A tool_calls delta must never ride the same chunk as the usage
	// envelope (the terminal chunk carries no delta content).
	var gotToolCalls []json.RawMessage
	var final *core.ChatCompletionChunk
	for i := range chunks {
		c := chunks[i]
		if c.Usage != nil {
			final = &chunks[i]
			continue
		}
		for _, ch := range c.Choices {
			if len(ch.Delta.ToolCalls) > 0 {
				gotToolCalls = append(gotToolCalls, ch.Delta.ToolCalls)
			}
		}
	}

	// Intact + in order: as many tool_calls deltas as emitted, each JSON-equal to its source.
	if len(gotToolCalls) != len(fragments) {
		t.Fatalf("received %d tool_calls deltas, want %d", len(gotToolCalls), len(fragments))
	}
	for i, want := range fragments {
		if !jsonEqual(t, gotToolCalls[i], want) {
			t.Fatalf("tool_calls delta[%d] = %s, want %s (must relay verbatim)", i, gotToolCalls[i], want)
		}
	}

	// Terminal settled-usage chunk carries the seam-settled cost/is_byok over the relayed
	// token counts, exactly as the content-streaming path does.
	if final == nil {
		t.Fatal("stream missing terminal usage chunk with settled cost/is_byok")
	}
	if final.Usage.PromptTokens != pt || final.Usage.CompletionTokens != ct {
		t.Fatalf("final usage tokens = %d/%d, want %d/%d", final.Usage.PromptTokens, final.Usage.CompletionTokens, pt, ct)
	}
	if final.Usage.Cost != price.CostUSD(pt, ct, 0, 0) {
		t.Fatalf("final usage cost = %v, want %v (catalog list price)", final.Usage.Cost, price.CostUSD(pt, ct, 0, 0))
	}

	// Still meters exactly one event into the linked ledger — a tool-call stream bills like
	// any other completion; the tool_calls passthrough adds no metering.
	if f.RecordedEventCount() != 1 {
		t.Fatalf("recorded events = %d, want 1", f.RecordedEventCount())
	}
	if f.Upstream.Calls() != 1 {
		t.Fatalf("upstream calls = %d, want 1", f.Upstream.Calls())
	}
}

// jsonEqual reports whether two JSON payloads are semantically equal (whitespace/key-order
// independent), so a verbatim-relay assertion is not defeated by re-serialization.
func jsonEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		t.Fatalf("unmarshal %s: %v", a, err)
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		t.Fatalf("unmarshal %s: %v", b, err)
	}
	return reflect.DeepEqual(av, bv)
}

// TestMeteredNonStreamCarriesSettledUsage covers the buffered path: the response carries the
// seam-settled cost/is_byok and the ledger debits identically.
func TestMeteredNonStreamCarriesSettledUsage(t *testing.T) {
	f := metertest.New(t)
	h, price := meteredHandler(t, f)
	srv := httptest.NewServer(h)
	defer srv.Close()

	pt, ct := f.Upstream.PromptTokens, f.Upstream.CompletionTokens
	body := `{"model":"` + f.Model + `","messages":[{"role":"user","content":"hi there"}]}`
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	var raw map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	usage, _ := raw["usage"].(map[string]any)
	if usage == nil {
		t.Fatal("response missing usage envelope")
	}
	if got := usage["cost"]; got != price.CostUSD(pt, ct, 0, 0) {
		t.Fatalf("usage.cost = %v, want %v (seam-settled catalog price)", got, price.CostUSD(pt, ct, 0, 0))
	}
	if usage["is_byok"] != false {
		t.Fatalf("usage.is_byok = %v, want false", usage["is_byok"])
	}
	if f.RecordedEventCount() != 1 {
		t.Fatalf("recorded events = %d, want 1", f.RecordedEventCount())
	}
}

// TestDepletedWalletYields402BeforeEgress is the ground-source 402 path (DoD #5): a nested
// sub-wallet below the reservation is rejected with 402 BEFORE any provider egress — the
// mock upstream is never called and nothing is metered.
func TestDepletedWalletYields402BeforeEgress(t *testing.T) {
	f := metertest.New(t, metertest.WithRootBalanceMicro(10)) // below even a few-word estimate
	h, _ := meteredHandler(t, f)
	srv := httptest.NewServer(h)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(streamBody(f.Model)))
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402", resp.StatusCode)
	}
	if f.Upstream.Calls() != 0 {
		t.Fatalf("upstream calls = %d, want 0 (402 before egress)", f.Upstream.Calls())
	}
	if f.RecordedEventCount() != 0 {
		t.Fatalf("recorded events = %d, want 0 (no tokens metered)", f.RecordedEventCount())
	}
}

// TestUnknownKeyRejected — an invalid Bearer is a 401 from the linked resolver, surfaced
// unchanged; no egress.
func TestUnknownKeyRejected(t *testing.T) {
	f := metertest.New(t)
	h, _ := meteredHandler(t, f)
	srv := httptest.NewServer(h)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(streamBody(f.Model)))
	req.Header.Set("Authorization", "Bearer fr-sk-ffffffffffffffffffffffffffffffff")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	if f.Upstream.Calls() != 0 {
		t.Fatalf("upstream calls = %d, want 0", f.Upstream.Calls())
	}
}

// reserveFailMeter wraps the linked seam but forces Reserve to fail. It is the C-6 probe:
// even with a healthy Resolve/Estimate/Credential, if Reserve does not succeed the router
// produces NO provider egress — proving egress is structurally gated on the reservation.
type reserveFailMeter struct {
	frmeter.Meter
}

func (m reserveFailMeter) Reserve(context.Context, frmeter.TenantRef, int64) (frmeter.Reservation, error) {
	return frmeter.Reservation{}, errors.New("reserve refused")
}

// TestUnbypassable_NoEgressWithoutReserve proves C-6: with a Meter whose Reserve fails, a
// well-formed request reaches no provider — there is no egress path that skips the seam's
// reservation. (The provider is reachable only through the reservation-gated egress.)
func TestUnbypassable_NoEgressWithoutReserve(t *testing.T) {
	f := metertest.New(t)
	cat := f.Catalog(t)
	f.Runtime.SetPrice(f.Model, mustPrice(t, cat, f.Model))

	h := core.NewHandler(core.Config{
		Meter:   reserveFailMeter{Meter: f.Meter},
		Catalog: cat,
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(streamBody(f.Model)))
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		t.Fatalf("status = 200, want a non-OK error when Reserve fails")
	}
	if f.Upstream.Calls() != 0 {
		t.Fatalf("upstream calls = %d, want 0 — egress happened without a reservation", f.Upstream.Calls())
	}
	if f.RecordedEventCount() != 0 {
		t.Fatalf("recorded events = %d, want 0", f.RecordedEventCount())
	}
}

// TestModelsCatalogSurface — GET /models returns the oracle {"data":[...]} envelope from the
// catalog when routing is wired.
func TestModelsCatalogSurface(t *testing.T) {
	f := metertest.New(t)
	h, _ := meteredHandler(t, f)
	srv := httptest.NewServer(h)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/v1/models")
	if err != nil {
		t.Fatalf("GET /models: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Data) != 1 || out.Data[0].ID != f.Model {
		t.Fatalf("models data = %+v, want one %q", out.Data, f.Model)
	}
}

func mustPrice(t *testing.T, c *catalog.Catalog, model string) metering.Price {
	t.Helper()
	p, ok := c.PriceSource().Price(model)
	if !ok {
		t.Fatalf("no catalog price for %q", model)
	}
	return p
}
