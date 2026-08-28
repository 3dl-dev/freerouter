// HTTP-SURFACE HALVES of the conformance gate (contract.md §8). The seam-level
// C-assertions in conformance_test.go drive freerouter's linked meter directly; the
// tests here drive the REAL metered HTTP handler (core.NewHandler) over that same
// linked meter via httptest — nothing mocked at the meter boundary, only the provider
// is internal/metertest's in-process mock upstream. They were deferred while egress was
// a stub (2a5); with routing un-stubbed (ffa) they land here (freerouter-753):
//
//	C-6  TestC06_HTTP_*  — a real POST /chat/completions Reserves BEFORE egress; a
//	     Reserve-failing / depleted request returns 402 and the upstream is NEVER called
//	     (rejection gate: no token leaves un-metered).
//	C-13 TestC13_HTTP_*  — the streamed response mirrors the oracle SSE framing: `data:`
//	     chunks (object=chat.completion.chunk), a terminal chunk carrying the seam-SETTLED
//	     usage (cost/is_byok) that equals Meter.Generation(id), then `[DONE]`.
//	C-14 TestC14_HTTP_*  — GET /generation?id= and GET /credits return the oracle JSON
//	     shapes, sourced from the linked ledger (values match a just-metered request);
//	     guardrails 400/404/401.
//	C-16 TestC16_HTTP_*  — FC1 incremental streaming: the first `data:` byte reaches the
//	     client BEFORE the upstream's final chunk (flush-per-event / no whole-response
//	     buffering), within the stream deadline.
package conformance_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/core"
	frmeter "github.com/3dl-dev/freerouter/internal/meter"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// meteredServer wires the REAL core handler over the fixture's linked meter + a catalog
// whose provider egresses to the fixture's mock upstream, wiring the adapter's declared
// LIST PRICE into the meter so the settled cost ORIGINATES from the catalog, not a test
// literal. It starts an httptest server (closed via t.Cleanup) and returns it plus the
// price the seam settles on. Nothing is mocked at the meter boundary.
func meteredServer(t *testing.T, f *metertest.Fixture) (*httptest.Server, metering.Price) {
	t.Helper()
	cat := f.Catalog(t)
	price, ok := cat.PriceSource().Price(f.Model)
	if !ok {
		t.Fatalf("catalog has no price for %q", f.Model)
	}
	f.Runtime.SetPrice(f.Model, price)
	h := core.NewHandler(core.Config{
		Meter:   f.Meter,
		Catalog: cat,
		Now:     func() time.Time { return time.Unix(1700000000, 0) },
		NewID:   func() string { return "chatcmpl-fallback" },
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, price
}

func chatBody(model string, stream bool) string {
	s := ""
	if stream {
		s = `,"stream":true`
	}
	return `{"model":"` + model + `","messages":[{"role":"user","content":"hello nested metered world"}]` + s + `}`
}

// post issues a POST with a Bearer key and returns the response (caller closes Body).
func post(t *testing.T, url, bearer, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build POST: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	return resp
}

// getStatus issues a GET with an optional Bearer and returns status + decoded-into-v body.
func getStatus(t *testing.T, url, bearer string, v any) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("build GET: %v", err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	if v != nil && resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
			t.Fatalf("decode GET %s: %v", url, err)
		}
	}
	return resp.StatusCode
}

// ─── C-6 (HTTP): Reserve gates egress at the handler ─────────────────────────

// C-6 (HTTP, REJECTION GATE): a real POST to the metered handler whose sub-wallet is
// depleted returns the oracle 402 and the mock upstream is NEVER called — no token
// leaves un-metered (CONTRACT-SEAM-2). The seam-level half (conformance_test.go
// TestC06_FailedReserveGatesEgress) proves Reserve gates the lifecycle; this proves the
// HTTP handler wires that gate before any egress on the real wire.
func TestC06_HTTP_DepletedTenantReturns402NoUnmeteredEgress(t *testing.T) {
	f := metertest.New(t, metertest.WithRootBalanceMicro(10)) // below any estimate
	srv, _ := meteredServer(t, f)

	resp := post(t, srv.URL+"/v1/chat/completions", metertest.DevKey, chatBody(f.Model, false))
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402 (depleted sub-wallet)", resp.StatusCode)
	}
	// The rejection is the oracle error envelope {error:{code,message}} at 402.
	var apiErr core.APIError
	if err := json.NewDecoder(resp.Body).Decode(&apiErr); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	if apiErr.Error.Code != http.StatusPaymentRequired {
		t.Fatalf("error.code = %d, want 402", apiErr.Error.Code)
	}
	// No token left un-metered: the provider was never reached and nothing was recorded.
	if f.Upstream.Calls() != 0 {
		t.Fatalf("upstream calls = %d, want 0 (egress gated by Reserve before the provider)", f.Upstream.Calls())
	}
	if f.RecordedEventCount() != 0 {
		t.Fatalf("recorded events = %d, want 0 (no tokens metered)", f.RecordedEventCount())
	}
}

// reserveFailMeter wraps the linked seam but forces Reserve to fail — the C-6 structural
// probe: with a healthy Resolve/Estimate/Credential, if Reserve does not succeed the
// handler produces NO completion and reaches NO provider. Egress is structurally gated on
// the reservation handle (egress.go), not on the handler remembering to check.
type reserveFailMeter struct{ frmeter.Meter }

func (reserveFailMeter) Reserve(context.Context, frmeter.TenantRef, int64) (frmeter.Reservation, error) {
	return frmeter.Reservation{}, errors.New("reserve refused")
}

// C-6 (HTTP, structural): with a Meter test-double whose Reserve fails, a well-formed POST
// yields no completion (non-200) and the mock upstream is never called — proving the egress
// path calls Reserve FIRST and cannot be reached without a live reservation.
func TestC06_HTTP_ReserveFailureProducesNoCompletion(t *testing.T) {
	f := metertest.New(t)
	cat := f.Catalog(t)
	price, ok := cat.PriceSource().Price(f.Model)
	if !ok {
		t.Fatalf("catalog has no price for %q", f.Model)
	}
	f.Runtime.SetPrice(f.Model, price)
	h := core.NewHandler(core.Config{Meter: reserveFailMeter{Meter: f.Meter}, Catalog: cat})
	srv := httptest.NewServer(h)
	defer srv.Close()

	resp := post(t, srv.URL+"/v1/chat/completions", metertest.DevKey, chatBody(f.Model, false))
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		t.Fatalf("status = 200, want a non-OK error when Reserve fails (no completion)")
	}
	if f.Upstream.Calls() != 0 {
		t.Fatalf("upstream calls = %d, want 0 — egress happened without a reservation", f.Upstream.Calls())
	}
	if f.RecordedEventCount() != 0 {
		t.Fatalf("recorded events = %d, want 0", f.RecordedEventCount())
	}
}

// ─── C-13 (HTTP): OpenAI SSE framing + settled terminal usage ────────────────

// sseEvent is one decoded `data:` payload from an SSE body, in order; Done marks [DONE].
type sseEvent struct {
	Done  bool
	Chunk core.ChatCompletionChunk
	Raw   string
}

// readSSE reads an SSE body into its ordered `data:` events, preserving framing so a test
// can assert the terminal [DONE] sentinel and per-event object shape.
func readSSE(t *testing.T, body io.Reader) []sseEvent {
	t.Helper()
	var out []sseEvent
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			out = append(out, sseEvent{Done: true, Raw: payload})
			continue
		}
		var c core.ChatCompletionChunk
		if err := json.Unmarshal([]byte(payload), &c); err != nil {
			t.Fatalf("decode SSE chunk %q: %v", payload, err)
		}
		out = append(out, sseEvent{Chunk: c, Raw: payload})
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan SSE: %v", err)
	}
	return out
}

// C-13 (HTTP): a streamed completion delivers OpenAI-shaped chat.completion.chunk SSE
// framing — `data:` lines, object=="chat.completion.chunk", a role delta then content
// deltas, a TERMINAL chunk carrying the seam-SETTLED usage (cost/is_byok), then `[DONE]`.
// The final chunk's usage equals Meter.Generation(id) for the completion id (the seam's
// authoritative settled numbers, CONTRACT-STREAM-3 / CONTRACT-EGRESS-3).
func TestC13_HTTP_StreamFramingMirrorsOracleSettledUsage(t *testing.T) {
	f := metertest.New(t)
	srv, price := meteredServer(t, f)
	pt, ct := f.Upstream.PromptTokens, f.Upstream.CompletionTokens

	resp := post(t, srv.URL+"/v1/chat/completions", metertest.DevKey, chatBody(f.Model, true))
	defer resp.Body.Close()
	if ctype := resp.Header.Get("Content-Type"); ctype != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ctype)
	}

	events := readSSE(t, resp.Body)
	if len(events) < 3 {
		t.Fatalf("got %d SSE events, want role+content+usage+[DONE]", len(events))
	}
	// Framing: the LAST event is the [DONE] sentinel; every earlier event is a
	// chat.completion.chunk. Exactly one carries the settled usage envelope.
	if last := events[len(events)-1]; !last.Done {
		t.Fatalf("last SSE event = %q, want [DONE] sentinel", last.Raw)
	}
	var sawRole, sawContent bool
	var final *core.ChatCompletionChunk
	usageCount := 0
	for _, e := range events[:len(events)-1] {
		if e.Done {
			t.Fatalf("[DONE] appeared before the terminal position")
		}
		if e.Chunk.Object != "chat.completion.chunk" {
			t.Fatalf("chunk object = %q, want chat.completion.chunk", e.Chunk.Object)
		}
		if e.Chunk.Usage != nil {
			usageCount++
			c := e.Chunk
			final = &c
			continue
		}
		for _, ch := range e.Chunk.Choices {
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
	if usageCount != 1 || final == nil {
		t.Fatalf("terminal usage chunks = %d, want exactly 1 carrying settled cost/is_byok", usageCount)
	}

	// The terminal usage carries the SEAM's settled numbers (not recomputed by freerouter).
	if final.Usage.PromptTokens != pt || final.Usage.CompletionTokens != ct {
		t.Fatalf("final usage tokens = %d/%d, want %d/%d", final.Usage.PromptTokens, final.Usage.CompletionTokens, pt, ct)
	}
	wantCostUSD := price.CostUSD(pt, ct, 0, 0)
	if final.Usage.Cost != wantCostUSD {
		t.Fatalf("final usage cost = %v, want %v (catalog list price, seam-settled)", final.Usage.Cost, wantCostUSD)
	}
	if final.Usage.IsBYOK {
		t.Fatalf("is_byok = true, want false (operator-root custody)")
	}

	// The final chunk's usage equals Meter.Generation(id) for the completion id — the
	// same authoritative settled record the ledger returns for GET /generation.
	tenant, err := f.Meter.Resolve(context.Background(), metertest.DevKey)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	gen := f.Generation(t, tenant, final.ID)
	if gen.InputTokens != final.Usage.PromptTokens || gen.OutputTokens != final.Usage.CompletionTokens {
		t.Fatalf("Generation tokens = %d/%d, want final usage %d/%d",
			gen.InputTokens, gen.OutputTokens, final.Usage.PromptTokens, final.Usage.CompletionTokens)
	}
	if gen.CostUSD != final.Usage.Cost {
		t.Fatalf("Generation cost = %v, want final usage cost %v", gen.CostUSD, final.Usage.Cost)
	}
}

// ─── C-14 (HTTP): GET /generation + GET /credits oracle shapes ───────────────

// C-14 (HTTP): GET /api/v1/generation?id= and GET /api/v1/credits return the oracle JSON
// shapes, sourced from the LINKED ledger — the values match a just-metered request (the
// balance reflects exactly that request's debit; the generation record carries its settled
// cost/tokens). Guardrails: missing id → 400, unknown id → 404, absent/invalid key → 401.
func TestC14_HTTP_GenerationAndCreditsOracleShape(t *testing.T) {
	f := metertest.New(t)
	srv, price := meteredServer(t, f)
	const start = metertest.DefaultRootBalanceMicro
	pt, ct := f.Upstream.PromptTokens, f.Upstream.CompletionTokens
	wantCostUSD := price.CostUSD(pt, ct, 0, 0)
	wantCostMicro := int64(wantCostUSD * 1_000_000)

	// Meter one real request through the HTTP handler; capture its completion id.
	resp := post(t, srv.URL+"/chat/completions", metertest.DevKey, chatBody(f.Model, false))
	var completion struct {
		ID    string            `json:"id"`
		Usage core.MeteredUsage `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&completion); err != nil {
		resp.Body.Close()
		t.Fatalf("decode completion: %v", err)
	}
	resp.Body.Close()
	if completion.ID == "" {
		t.Fatalf("completion carried no id to look the generation up by")
	}

	// GET /credits — oracle wallet shape, backed by the linked BalanceStore. The balance
	// is exactly the pre-metered start minus this request's settled debit.
	var credits core.CreditsResponse
	if s := getStatus(t, srv.URL+"/api/v1/credits", metertest.DevKey, &credits); s != http.StatusOK {
		t.Fatalf("GET /credits status = %d, want 200", s)
	}
	if credits.Data.BillingAccountID != "op-root" {
		t.Fatalf("credits billing_account_id = %q, want op-root", credits.Data.BillingAccountID)
	}
	if credits.Data.BalanceMicro != start-wantCostMicro {
		t.Fatalf("credits balance_micro = %d, want %d (linked-store debit)", credits.Data.BalanceMicro, start-wantCostMicro)
	}
	if credits.Data.TotalCredits != float64(start-wantCostMicro)/1_000_000 {
		t.Fatalf("credits total_credits = %v, want %v", credits.Data.TotalCredits, float64(start-wantCostMicro)/1_000_000)
	}

	// GET /generation?id= — oracle per-request shape, backed by the linked ledger read.
	var gen core.GenerationResponse
	if s := getStatus(t, srv.URL+"/api/v1/generation?id="+completion.ID, metertest.DevKey, &gen); s != http.StatusOK {
		t.Fatalf("GET /generation status = %d, want 200", s)
	}
	if gen.Data.ID != completion.ID {
		t.Fatalf("generation id = %q, want %q", gen.Data.ID, completion.ID)
	}
	if gen.Data.Model != f.Model {
		t.Fatalf("generation model = %q, want %q", gen.Data.Model, f.Model)
	}
	if gen.Data.TokensPrompt != pt || gen.Data.TokensCompletion != ct {
		t.Fatalf("generation tokens = %d/%d, want %d/%d", gen.Data.TokensPrompt, gen.Data.TokensCompletion, pt, ct)
	}
	if gen.Data.TotalCost != wantCostUSD || gen.Data.Usage != wantCostUSD {
		t.Fatalf("generation cost = %v/%v, want %v (settled)", gen.Data.TotalCost, gen.Data.Usage, wantCostUSD)
	}
	if gen.Data.IsBYOK {
		t.Fatalf("generation is_byok = true, want false")
	}

	// Guardrails.
	if s := getStatus(t, srv.URL+"/api/v1/generation", metertest.DevKey, nil); s != http.StatusBadRequest {
		t.Fatalf("GET /generation (no id) status = %d, want 400", s)
	}
	if s := getStatus(t, srv.URL+"/api/v1/generation?id=does-not-exist", metertest.DevKey, nil); s != http.StatusNotFound {
		t.Fatalf("GET /generation (unknown id) status = %d, want 404", s)
	}
	if s := getStatus(t, srv.URL+"/api/v1/credits", "", nil); s != http.StatusUnauthorized {
		t.Fatalf("GET /credits (no key) status = %d, want 401", s)
	}
	if s := getStatus(t, srv.URL+"/api/v1/credits", "fr-sk-ffffffffffffffffffffffffffffffff", nil); s != http.StatusUnauthorized {
		t.Fatalf("GET /credits (unknown key) status = %d, want 401", s)
	}
}

// ─── C-16 (HTTP): FC1 incremental streaming (first byte before last) ─────────

// C-16 (HTTP): the gateway streams incrementally — the first `data:` byte reaches the
// client BEFORE the upstream's final chunk, proving flush-per-event with no whole-response
// buffering. The mock upstream HOLDS its terminal chunk until the test releases it; the
// test releases it only AFTER reading the first client byte. A buffering relay could never
// deliver that first byte (it would block waiting for the upstream to finish), so it would
// deadlock and time out — this passes only for a genuinely incremental relay, within the
// stream deadline.
func TestC16_HTTP_FirstByteBeforeUpstreamFinalChunk(t *testing.T) {
	f := metertest.New(t)
	f.Upstream.HoldFinal = make(chan struct{})
	srv, _ := meteredServer(t, f)

	resp := post(t, srv.URL+"/v1/chat/completions", metertest.DevKey, chatBody(f.Model, true))
	defer resp.Body.Close()
	if ctype := resp.Header.Get("Content-Type"); ctype != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ctype)
	}

	var releaseOnce sync.Once
	var firstAt, finalAt, doneAt time.Time
	var sawFinalUsage bool

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	deadline := time.Now().Add(30 * time.Second) // test guard; well below the stream deadline
	for sc.Scan() {
		if time.Now().After(deadline) {
			t.Fatal("stream did not complete within the test guard — relay may be buffering")
		}
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))

		if firstAt.IsZero() {
			// A byte reached the client. Only now do we let the upstream send its final
			// chunk — so the first client byte provably precedes the upstream's terminal.
			firstAt = time.Now()
			releaseOnce.Do(func() { close(f.Upstream.HoldFinal) })
		}
		if payload == "[DONE]" {
			doneAt = time.Now()
			break
		}
		var c core.ChatCompletionChunk
		if err := json.Unmarshal([]byte(payload), &c); err != nil {
			t.Fatalf("decode SSE chunk %q: %v", payload, err)
		}
		if c.Usage != nil {
			finalAt = time.Now()
			sawFinalUsage = true
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan SSE: %v", err)
	}
	// Safety: ensure the hold is released even if the loop exited early.
	releaseOnce.Do(func() { close(f.Upstream.HoldFinal) })

	if firstAt.IsZero() {
		t.Fatal("client received no data byte — relay produced nothing")
	}
	if !sawFinalUsage {
		t.Fatal("stream carried no terminal usage chunk")
	}
	if doneAt.IsZero() {
		t.Fatal("stream never terminated with [DONE]")
	}
	// The first byte was delivered strictly before the settled terminal chunk — which the
	// upstream could not emit until after the first byte was received (the hold). This is
	// the incremental-delivery proof: a whole-response-buffering relay cannot reach here.
	if !firstAt.Before(finalAt) {
		t.Fatalf("first byte at %v not before terminal usage chunk at %v (no incremental delivery)", firstAt, finalAt)
	}
}
