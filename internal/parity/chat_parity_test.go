package parity_test

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/parity"
)

// acceptedChatResultMissing is the DOCUMENTED, tracked set of oracle-REQUIRED
// chat.completion response fields freerouter does not yet emit. It is now EMPTY: parity epic
// #5 added the nullable `system_fingerprint` (a router has no single stable backend
// fingerprint, so it is emitted as JSON null, which the oracle allows) to the metered
// response envelope, closing the last ChatResult gap. The ratchet keeps it at zero.
// Streaming chunks, choices, message, delta and usage are all fully oracle-conformant.
var acceptedChatResultMissing = []string{}

// TestChat_ResponseEnvelopeParity drives a real metered NON-STREAMING chat round-trip
// through freerouter (POST /v1/chat/completions, reserve→egress→settle against the mock
// upstream) and asserts the response envelope conforms to the oracle `ChatResult` schema
// and its nested `ChatChoice` / `ChatAssistantMessage` / `ChatUsage` components — all
// derived from the captured OpenAPI fixture.
func TestChat_ResponseEnvelopeParity(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}
	srv := chatServer(t)

	resp := postChat(t, srv, `{"model":"`+metertest.DefaultModel+`","messages":[{"role":"user","content":"hello parity"}]}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /chat/completions status = %d, want 200", resp.StatusCode)
	}
	var obj map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&obj); err != nil {
		t.Fatalf("decode chat response: %v", err)
	}

	// Top-level envelope vs oracle ChatResult.
	r := parity.Compare("POST /chat/completions response vs oracle `ChatResult`", obj, openapi.ObjectSchema("ChatResult"))
	assertRatchet(t, r, acceptedChatResultMissing)

	// choices[] shape vs ChatChoice, and the assistant message vs ChatAssistantMessage.
	choice := firstChoice(t, obj)
	rc := parity.Compare("chat response choices[0] vs oracle `ChatChoice`", choice, openapi.ObjectSchema(openapi.RefComponent("ChatResult", "choices")))
	assertRatchet(t, rc, nil)

	msg, ok := choice["message"].(map[string]any)
	if !ok {
		t.Fatalf("choices[0].message is not an object: %T", choice["message"])
	}
	rm := parity.Compare("chat response message vs oracle `ChatAssistantMessage`", msg, openapi.ObjectSchema(openapi.RefComponent(openapi.RefComponent("ChatResult", "choices"), "message")))
	assertRatchet(t, rm, nil)

	// usage envelope (incl. the moat cost/is_byok, which ARE documented ChatUsage fields).
	usage, ok := obj["usage"].(map[string]any)
	if !ok {
		t.Fatalf("response.usage is not an object: %T", obj["usage"])
	}
	ru := parity.Compare("chat response usage vs oracle `ChatUsage`", usage, openapi.ObjectSchema(openapi.RefComponent("ChatResult", "usage")))
	assertRatchet(t, ru, nil)

	// The SERVED-PROVIDER indicator (routing-engine outcome F): freerouter_metadata and its
	// nested endpoints/available[] conform field-by-field to the oracle's equivalent
	// (EndpointsMetadata / EndpointInfo) — so the served endpoint freerouter surfaces reads
	// exactly the same SHAPE as OpenRouter's own metadata does. This is a documented
	// (optional) ChatResult field; emitting it adds no missing-required gap.
	//
	// NOTE — the field NAME is the one deliberate, operator-approved brand divergence from
	// the parity oracle: freerouter serves this block as `freerouter_metadata` instead of
	// the oracle's `openrouter_metadata`, because a competitor's brand does not belong in our
	// wire responses. test/oracle/ is untouched — the literal string "openrouter_metadata"
	// below is the ORACLE fixture's own (unchanged) field key, looked up by name to find the
	// SHAPE we must still match; it names the oracle, not us. Every other field stays
	// oracle-conformant by name; only this one is intentionally renamed, and only its NAME
	// diverges — its SHAPE is asserted identical to the oracle's.
	assertServedProviderMetadata(t, openapi, obj, "ChatResult")
}

// assertServedProviderMetadata compares the emitted freerouter_metadata block (and its nested
// endpoints/available[0]) against the oracle's equivalent schemas, and asserts exactly one
// endpoint is marked selected (the served endpoint). `parent` is the enclosing oracle schema
// (ChatResult or ChatStreamChunk). See the divergence note at the call site: our response
// carries this block under the renamed field `freerouter_metadata`, while the literal oracle
// lookup key below stays `openrouter_metadata` because that names the unchanged oracle schema.
func assertServedProviderMetadata(t *testing.T, openapi *parity.OpenAPI, obj map[string]any, parent string) {
	t.Helper()
	meta, ok := obj["freerouter_metadata"].(map[string]any)
	if !ok {
		t.Fatalf("%s.freerouter_metadata is not an object (served-provider indicator absent): %T", parent, obj["freerouter_metadata"])
	}
	metaComponent := openapi.RefComponent(parent, "openrouter_metadata") // oracle's own field key — see note above
	rm := parity.Compare(parent+".freerouter_metadata vs oracle `"+metaComponent+"` shape", meta, openapi.ObjectSchema(metaComponent))
	assertRatchet(t, rm, nil)

	eps, ok := meta["endpoints"].(map[string]any)
	if !ok {
		t.Fatalf("freerouter_metadata.endpoints is not an object: %T", meta["endpoints"])
	}
	re := parity.Compare("freerouter_metadata.endpoints vs oracle `EndpointsMetadata`", eps, openapi.ObjectSchema(openapi.RefComponent(metaComponent, "endpoints")))
	assertRatchet(t, re, nil)

	avail, ok := eps["available"].([]any)
	if !ok || len(avail) == 0 {
		t.Fatalf("freerouter_metadata.endpoints.available is empty: %v", eps["available"])
	}
	ei, ok := avail[0].(map[string]any)
	if !ok {
		t.Fatalf("available[0] is not an object: %T", avail[0])
	}
	rei := parity.Compare("freerouter_metadata endpoint vs oracle `EndpointInfo`", ei, openapi.ObjectSchema(openapi.RefComponent("EndpointsMetadata", "available")))
	assertRatchet(t, rei, nil)

	// Exactly one endpoint is the served (selected) one — the served-provider indicator.
	selected := 0
	for _, e := range avail {
		if m, ok := e.(map[string]any); ok {
			if b, _ := m["selected"].(bool); b {
				selected++
			}
		}
	}
	if selected != 1 {
		t.Fatalf("freerouter_metadata marked %d endpoints selected, want exactly 1 (the served endpoint)", selected)
	}
}

// TestChat_StreamEnvelopeParity drives a real metered STREAMING chat round-trip and
// asserts the SSE framing (`data:` chunks + terminal `[DONE]`) and the chunk envelope
// conform to the oracle `ChatStreamChunk` / `ChatStreamChoice` / `ChatStreamDelta` /
// `ChatUsage` schemas from the captured OpenAPI fixture.
func TestChat_StreamEnvelopeParity(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}
	srv := chatServer(t)

	resp := postChat(t, srv, `{"model":"`+metertest.DefaultModel+`","messages":[{"role":"user","content":"hello parity stream"}],"stream":true}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("stream Content-Type = %q, want text/event-stream", ct)
	}

	chunks, sawDone := readSSEChunks(t, resp.Body)
	if !sawDone {
		t.Fatal("SSE stream never terminated with the oracle `[DONE]` sentinel")
	}
	if len(chunks) < 2 {
		t.Fatalf("got %d SSE chunks, want at least a content chunk + a usage chunk", len(chunks))
	}

	// Split into a representative CONTENT chunk and the TERMINAL usage chunk.
	var content, usageChunk map[string]any
	for _, c := range chunks {
		if _, has := c["usage"]; has && c["usage"] != nil {
			usageChunk = c
			continue
		}
		if content == nil && hasDeltaContentOrRole(c) {
			content = c
		}
	}
	if content == nil {
		t.Fatal("stream carried no content/role chunk to shape-check")
	}
	if usageChunk == nil {
		t.Fatal("stream carried no terminal usage chunk")
	}

	// Chunk envelope vs ChatStreamChunk.
	rc := parity.Compare("SSE chunk vs oracle `ChatStreamChunk`", content, openapi.ObjectSchema("ChatStreamChunk"))
	assertRatchet(t, rc, nil)

	// choices[0] vs ChatStreamChoice, delta vs ChatStreamDelta.
	ch := firstChoice(t, content)
	rch := parity.Compare("SSE choices[0] vs oracle `ChatStreamChoice`", ch, openapi.ObjectSchema(openapi.RefComponent("ChatStreamChunk", "choices")))
	assertRatchet(t, rch, nil)

	delta, ok := ch["delta"].(map[string]any)
	if !ok {
		t.Fatalf("SSE choices[0].delta is not an object: %T", ch["delta"])
	}
	rd := parity.Compare("SSE delta vs oracle `ChatStreamDelta`", delta, openapi.ObjectSchema(openapi.RefComponent(openapi.RefComponent("ChatStreamChunk", "choices"), "delta")))
	assertRatchet(t, rd, nil)

	// Terminal usage chunk's usage vs ChatUsage (cost/is_byok are documented fields).
	usage, ok := usageChunk["usage"].(map[string]any)
	if !ok {
		t.Fatalf("terminal chunk usage is not an object: %T", usageChunk["usage"])
	}
	ru := parity.Compare("SSE terminal usage vs oracle `ChatUsage`", usage, openapi.ObjectSchema("ChatUsage"))
	assertRatchet(t, ru, nil)

	// The streaming served-provider indicator: the terminal chunk carries freerouter_metadata,
	// conforming to the oracle ChatStreamChunk.openrouter_metadata SHAPE (outcome F, streaming;
	// see the field-name divergence note above TestChat_ResponseEnvelopeParity's own assertion).
	assertServedProviderMetadata(t, openapi, usageChunk, "ChatStreamChunk")
}

// ── helpers ──────────────────────────────────────────────────────────────────────────

// chatServer stands up the REAL metered core handler over the shared metertest fixture
// (linked meter + a catalog egressing to the mock upstream). Nothing is mocked at the
// meter boundary; only the provider upstream is a stand-in.
func chatServer(t *testing.T) *httptest.Server {
	t.Helper()
	f := metertest.New(t)
	h := core.NewHandler(core.Config{
		Meter:   f.Meter,
		Catalog: f.Catalog(t),
		Now:     func() time.Time { return time.Unix(1700000000, 0) },
		NewID:   func() string { return "chatcmpl-parity" },
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func postChat(t *testing.T, srv *httptest.Server, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build POST: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /chat/completions: %v", err)
	}
	return resp
}

func firstChoice(t *testing.T, obj map[string]any) map[string]any {
	t.Helper()
	arr, ok := obj["choices"].([]any)
	if !ok || len(arr) == 0 {
		t.Fatalf("object has no choices[]: %v", obj["choices"])
	}
	c, ok := arr[0].(map[string]any)
	if !ok {
		t.Fatalf("choices[0] is not an object: %T", arr[0])
	}
	return c
}

func hasDeltaContentOrRole(chunk map[string]any) bool {
	arr, ok := chunk["choices"].([]any)
	if !ok || len(arr) == 0 {
		return false
	}
	c, ok := arr[0].(map[string]any)
	if !ok {
		return false
	}
	d, ok := c["delta"].(map[string]any)
	if !ok {
		return false
	}
	if s, ok := d["content"].(string); ok && s != "" {
		return true
	}
	if s, ok := d["role"].(string); ok && s != "" {
		return true
	}
	return false
}

// readSSEChunks reads an SSE body into its decoded `data:` chunk objects (in order) and
// whether the terminal `[DONE]` sentinel was seen — the oracle framing per OpenAPI's
// ChatStreamingResponse and openrouter-oracle §1.2.
func readSSEChunks(t *testing.T, body io.Reader) (chunks []map[string]any, sawDone bool) {
	t.Helper()
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			sawDone = true
			continue
		}
		var c map[string]any
		if err := json.Unmarshal([]byte(payload), &c); err != nil {
			t.Fatalf("decode SSE chunk %q: %v", payload, err)
		}
		chunks = append(chunks, c)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan SSE: %v", err)
	}
	return chunks, sawDone
}
