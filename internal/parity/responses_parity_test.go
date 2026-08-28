package parity_test

// responses_parity_test.go is the O4 oracle-parity ratchet for the Responses API surface
// (freerouter-834), following chat_parity_test.go's pattern: drive the REAL metered core
// handler and assert every emitted shape conforms to a component schema DERIVED from the
// captured OpenRouter OpenAPI fixture (test/oracle/openrouter/openapi.json) — never a
// hand-written expectation.
//
// SCHEMA-DERIVATION NOTE: several Responses component schemas compose via `allOf`
// (OpenResponsesResult = BaseResponsesResult ⊕ an inline override; every StreamEvents payload
// schema = a base-event ⊕ its own fields) — a shape parity.OpenAPI.ObjectSchema does not merge
// (it only reads a component's OWN direct `properties`). parity.OpenAPI.NodeSchema DOES walk
// `allOf` (it is exported for exactly this: inline path-response schemas), so componentSchema
// below feeds it a synthetic {"$ref": "#/components/schemas/<name>"} node — using ONLY the
// package's existing exported surface, no new schema.go helper — to get the fully-merged,
// fixture-derived schema for any named component, allOf-composed or not.
//
// The ONE gap that trick does not close: the Responses `Usage` component composes via `anyOf`
// (a nullable wrapper: allOf[OpenAIResponsesUsage, {cost,cost_details,is_byok,…}] | null), and
// NodeSchema only walks `allOf`. responsesUsageSchema below merges componentSchema's
// OpenAIResponsesUsage (the allOf-mergeable half) with cost/is_byok hand-derived from the same
// captured fixture (components.schemas.Usage.anyOf[0].allOf[1].properties — verified: cost
// type:[number,null], is_byok type:boolean, neither required in that branch) — grounded in the
// real fixture, just not mechanically walked, since the shared helper doesn't support anyOf.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/parity"
)

// bgCtx is the fixed background context responsesFakeServer registers its provider with.
var bgCtx = context.Background()

// errStreamUnsupported is returned by responsesFake.ChatStream — it is registered only for the
// non-stream parity tests, which never drive a streaming request through it.
var errStreamUnsupported = errors.New("responsesFake: streaming not scripted")

// componentSchema derives the fully allOf-merged Schema for a named oracle component, via a
// synthetic $ref node fed to the exported NodeSchema (see file header).
func componentSchema(o *parity.OpenAPI, name string) parity.Schema {
	return o.NodeSchema(map[string]any{"$ref": "#/components/schemas/" + name})
}

// responsesUsageSchema is componentSchema("OpenAIResponsesUsage") plus the moat cost/is_byok
// fields, hand-merged from the Usage anyOf branch (see file header).
func responsesUsageSchema(o *parity.OpenAPI) parity.Schema {
	s := componentSchema(o, "OpenAIResponsesUsage")
	s["cost"] = parity.FieldSpec{AllowedTypes: map[string]bool{parity.TNumber: true, parity.TNull: true}}
	s["is_byok"] = parity.FieldSpec{AllowedTypes: map[string]bool{parity.TBool: true}}
	return s
}

// loadRawOpenAPI reads the captured oracle openapi.json as a generic JSON tree, for the guard
// tests that need to inspect structure componentSchema/parity.OpenAPI does not expose (the raw
// `paths` set, a discriminator `mapping`, or a property's raw `const`/`description`).
func loadRawOpenAPI(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(parity.FixtureDir(), "openapi.json"))
	if err != nil {
		t.Fatalf("read oracle openapi.json: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse oracle openapi.json: %v", err)
	}
	return doc
}

// streamEventComponent maps a StreamEvents discriminator event `type` string (e.g.
// "response.output_text.delta") to its oracle component name (e.g. "TextDeltaEvent"), read
// straight from the captured fixture's discriminator.mapping — so a re-capture that adds/renames
// an event type flows into the comparison with no code edit.
func streamEventComponent(t *testing.T, doc map[string]any) map[string]string {
	t.Helper()
	schemas, _ := doc["components"].(map[string]any)["schemas"].(map[string]any)
	se, _ := schemas["StreamEvents"].(map[string]any)
	disc, _ := se["discriminator"].(map[string]any)
	mapping, _ := disc["mapping"].(map[string]any)
	if len(mapping) == 0 {
		t.Fatal("oracle StreamEvents.discriminator.mapping is empty — fixture may be broken")
	}
	out := make(map[string]string, len(mapping))
	for evtType, ref := range mapping {
		s, _ := ref.(string)
		out[evtType] = strings.TrimPrefix(s, "#/components/schemas/")
	}
	return out
}

// ── request-rejection guard (matches the oracle's documented stateless contract) ────────────

// TestResponses_RequestRejection_MatchesOracleStatelessContract grounds the pre-reservation 400
// rejection (store!=false / previous_response_id / background=true) in the oracle's OWN
// documented contract — ResponsesRequest.store is a `const:false` field and
// previous_response_id's description says non-null values are "rejected with a 400 error" — then
// drives the REAL rejection and asserts it matches.
func TestResponses_RequestRejection_MatchesOracleStatelessContract(t *testing.T) {
	doc := loadRawOpenAPI(t)
	schemas, _ := doc["components"].(map[string]any)["schemas"].(map[string]any)
	rr, _ := schemas["ResponsesRequest"].(map[string]any)
	props, _ := rr["properties"].(map[string]any)

	storeSchema, _ := props["store"].(map[string]any)
	if c, ok := storeSchema["const"]; !ok || c != false {
		t.Fatalf("oracle ResponsesRequest.store.const = %v (want false) — the stateless assumption freerouter's pre-reserve reject gate rests on may no longer hold", storeSchema["const"])
	}
	prevSchema, _ := props["previous_response_id"].(map[string]any)
	desc, _ := prevSchema["description"].(string)
	if !strings.Contains(strings.ToLower(desc), "rejected with a 400") {
		t.Fatalf("oracle ResponsesRequest.previous_response_id description no longer documents the 400 rejection: %q", desc)
	}
	bgSchema, _ := props["background"].(map[string]any)
	bgTypes, _ := bgSchema["type"].([]any)
	if len(bgTypes) != 2 {
		t.Fatalf("oracle ResponsesRequest.background.type = %v, want [boolean,null]", bgTypes)
	}

	f := metertest.New(t)
	h := core.NewHandler(core.Config{Meter: f.Meter, Catalog: f.Catalog(t), Now: parityNow, NewID: parityID})
	srv := httptest.NewServer(h)
	defer srv.Close()

	cases := []struct {
		name string
		body string
	}{
		{"store_true", `{"model":"` + metertest.DefaultModel + `","input":"hi","store":true}`},
		{"previous_response_id", `{"model":"` + metertest.DefaultModel + `","input":"hi","previous_response_id":"resp_123"}`},
		{"background_true", `{"model":"` + metertest.DefaultModel + `","input":"hi","background":true}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := responsesParityPost(t, srv, tc.body)
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (matches oracle's stateless contract)", resp.StatusCode)
			}
		})
	}
}

// ── stateless-surface guard: the oracle declares NO stateful Responses paths ─────────────────

// TestResponses_OracleDeclaresOnlyStatelessPaths asserts the oracle's path set contains the two
// stateless Responses paths (POST /responses, POST /presets/{slug}/responses) but NO stateful
// one (GET/{id}, /cancel, /delete, /input_items, or any other responses-scoped path). If a
// future re-capture adds one, this FAILS — a deliberate scope-upgrade signal that freerouter's
// stateless-only translation-layer design needs revisiting (mirrors
// TestTextCompletions_OracleLacksCompletionsPath's guard style).
func TestResponses_OracleDeclaresOnlyStatelessPaths(t *testing.T) {
	doc := loadRawOpenAPI(t)
	paths, _ := doc["paths"].(map[string]any)
	if len(paths) == 0 {
		t.Fatal("oracle openapi has no paths — fixture may be broken")
	}
	const (
		basePath   = "/responses"
		presetPath = "/presets/{slug}/responses"
	)
	if paths[basePath] == nil {
		t.Fatalf("oracle openapi lacks %s — fixture may be broken", basePath)
	}
	if paths[presetPath] == nil {
		t.Fatalf("oracle openapi lacks %s — fixture may be broken", presetPath)
	}

	forbidden := []string{
		"/responses/{response_id}", "/responses/{id}",
		"/responses/{response_id}/cancel", "/responses/{id}/cancel",
		"/responses/{response_id}/delete", "/responses/{id}/delete",
		"/responses/{response_id}/input_items", "/responses/{id}/input_items",
	}
	for _, p := range forbidden {
		if paths[p] != nil {
			t.Fatalf("oracle NOW declares %s — Responses gained a stateful path; freerouter's stateless-translate-only design needs a deliberate scope upgrade", p)
		}
	}

	// Stronger sweep: no OTHER path key mentions "responses" at all — the two stateless paths
	// are the surface's entirety, not just the ones this guard happened to enumerate.
	var extra []string
	for p := range paths {
		if p == basePath || p == presetPath {
			continue
		}
		if strings.Contains(p, "responses") {
			extra = append(extra, p)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		t.Fatalf("oracle NOW declares additional Responses-scoped path(s) %v beyond the two stateless ones — deliberate scope-upgrade signal", extra)
	}
}

// ── response envelope parity (non-stream) ────────────────────────────────────────────────────

// acceptedResponsesResultMissing tracks OpenResponsesResult oracle-required fields freerouter's
// stateless translation layer does not (yet) echo back. CLOSED (freerouter-991): the envelope now
// echoes the full request config (temperature/top_p/presence_penalty/frequency_penalty/
// instructions/metadata/parallel_tool_calls/tools/tool_choice) from the originating
// ResponsesRequest — see OpenResponsesResult.echoRequestConfig in internal/core/responses.go. The
// ratchet stays empty here so it FAILS if any of these ever silently regresses back to missing.
var acceptedResponsesResultMissing = []string{}

// responsesServer stands up the REAL metered core handler over the shared metertest fixture
// (linked meter + a catalog egressing to the mock upstream), mirroring chat_parity_test.go's
// chatServer.
func responsesServer(t *testing.T) (*metertest.Fixture, *httptest.Server) {
	t.Helper()
	f := metertest.New(t)
	h := core.NewHandler(core.Config{
		Meter: f.Meter, Catalog: f.Catalog(t), Now: parityNow,
		NewID: func() string { return "resp-parity" },
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return f, srv
}

func parityNow() time.Time { return time.Unix(1700000000, 0) }
func parityID() string     { return "resp-parity" }

func responsesParityPost(t *testing.T, srv *httptest.Server, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/responses", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build POST: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/responses: %v", err)
	}
	return resp
}

// TestResponses_ResponseEnvelopeParity drives a real metered non-streaming POST /responses and
// asserts the envelope conforms to the oracle `OpenResponsesResult` schema (allOf-merged with
// BaseResponsesResult), the served message output item conforms to `OutputMessage`, and the
// usage envelope conforms to `OpenAIResponsesUsage` + the moat cost/is_byok (Usage's anyOf
// branch) — all derived from the captured fixture.
func TestResponses_ResponseEnvelopeParity(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}
	_, srv := responsesServer(t)

	resp := responsesParityPost(t, srv, `{"model":"`+metertest.DefaultModel+`","input":"hello parity"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/responses status = %d, want 200", resp.StatusCode)
	}
	var obj map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&obj); err != nil {
		t.Fatalf("decode responses result: %v", err)
	}

	r := parity.Compare("POST /responses response vs oracle `OpenResponsesResult`", obj, componentSchema(openapi, "OpenResponsesResult"))
	assertRatchet(t, r, acceptedResponsesResultMissing)

	output, ok := obj["output"].([]any)
	if !ok || len(output) == 0 {
		t.Fatalf("response has no output[]: %v", obj["output"])
	}
	msg, ok := output[0].(map[string]any)
	if !ok {
		t.Fatalf("output[0] is not an object: %T", output[0])
	}
	rm := parity.Compare("responses output[0] (message) vs oracle `OutputMessage`", msg, componentSchema(openapi, "OutputMessage"))
	assertRatchet(t, rm, nil)

	usage, ok := obj["usage"].(map[string]any)
	if !ok {
		t.Fatalf("response.usage is not an object: %T", obj["usage"])
	}
	ru := parity.Compare("responses usage vs oracle `OpenAIResponsesUsage`+`Usage`.cost/is_byok", usage, responsesUsageSchema(openapi))
	assertRatchet(t, ru, nil)
}

// responsesFake is a scripted adapter.Provider (no egress) that serves the fixture's
// DefaultVendor/DefaultModel — registered in place of the fixture's real mock upstream so a
// test can script an exact ChatResponse (tool call / reasoning) the mock's fixed-reply upstream
// cannot produce for the non-stream path. It meters nothing — a pure translator.
type responsesFake struct {
	resp  *adapter.ChatResponse
	calls int
}

func (p *responsesFake) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug: metertest.DefaultVendor, DisplayName: metertest.DefaultVendor,
		Auth:         adapter.Auth{Scheme: "bearer"},
		OpenAICompat: adapter.OpenAICompat{ChatCompletionsPath: "/v1/chat/completions", Streaming: "sse"},
	}
}

func (p *responsesFake) Models(_ context.Context) ([]adapter.Model, error) {
	return []adapter.Model{{ID: metertest.DefaultModel, CanonicalSlug: metertest.DefaultModel, Name: metertest.DefaultModel, ContextLength: 8192}}, nil
}

func (p *responsesFake) Chat(_ context.Context, _ adapter.ChatRequest) (adapter.ChatResponse, error) {
	p.calls++
	return *p.resp, nil
}

func (p *responsesFake) ChatStream(_ context.Context, _ adapter.ChatRequest, _ func(adapter.ChatChunk) error) error {
	return errStreamUnsupported
}

var _ adapter.Provider = (*responsesFake)(nil)

// responsesFakeServer builds a real core handler over the fixture's linked meter (price +
// credential already set for DefaultVendor/DefaultModel by metertest.New) but a catalog
// carrying ONLY the given responsesFake — so the served response is exactly scripted.
func responsesFakeServer(t *testing.T, f *metertest.Fixture, p *responsesFake) *httptest.Server {
	t.Helper()
	cat := catalog.New()
	if err := cat.Register(bgCtx, p); err != nil {
		t.Fatalf("register responsesFake: %v", err)
	}
	h := core.NewHandler(core.Config{Meter: f.Meter, Catalog: cat, Now: parityNow, NewID: parityID})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// TestResponses_ToolCallOutputItemParity: a tool-calls-only served turn's function_call output
// item conforms to the oracle `OutputItemFunctionCall` schema.
func TestResponses_ToolCallOutputItemParity(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}
	f := metertest.New(t)
	p := &responsesFake{resp: &adapter.ChatResponse{
		ID: "parity-tool", Object: "chat.completion", Model: metertest.DefaultModel,
		Choices: []adapter.Choice{{
			Index: 0,
			Message: adapter.Message{Role: "assistant",
				ToolCalls: json.RawMessage(`[{"id":"call_abc","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]`)},
			FinishReason: "tool_calls",
		}},
		Usage: &adapter.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
	}}
	srv := responsesFakeServer(t, f, p)

	resp := responsesParityPost(t, srv, `{"model":"`+metertest.DefaultModel+`","input":"weather in Paris?"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var obj map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&obj); err != nil {
		t.Fatalf("decode: %v", err)
	}
	output, _ := obj["output"].([]any)
	if len(output) == 0 {
		t.Fatalf("no output items: %v", obj["output"])
	}
	fc, ok := output[0].(map[string]any)
	if !ok || fc["type"] != "function_call" {
		t.Fatalf("output[0] = %+v, want a function_call item", output[0])
	}
	r := parity.Compare("responses output[0] (function_call) vs oracle `OutputItemFunctionCall`", fc, componentSchema(openapi, "OutputItemFunctionCall"))
	assertRatchet(t, r, nil)
}

// TestResponses_ReasoningOutputItemParity: a served message's reasoning_details long-tail
// egresses a leading output item conforming to the oracle `OutputItemReasoning` schema.
func TestResponses_ReasoningOutputItemParity(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}
	f := metertest.New(t)
	p := &responsesFake{resp: &adapter.ChatResponse{
		ID: "parity-reasoning", Object: "chat.completion", Model: metertest.DefaultModel,
		Choices: []adapter.Choice{{
			Index: 0,
			Message: adapter.Message{
				Role: "assistant", Content: adapter.TextContent("the answer"),
				Extra: map[string]any{"reasoning_details": []any{
					map[string]any{"type": "reasoning.text", "text": "because reasons"},
				}},
			},
			FinishReason: "stop",
		}},
		Usage: &adapter.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
	}}
	srv := responsesFakeServer(t, f, p)

	resp := responsesParityPost(t, srv, `{"model":"`+metertest.DefaultModel+`","input":"think it through"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var obj map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&obj); err != nil {
		t.Fatalf("decode: %v", err)
	}
	output, _ := obj["output"].([]any)
	if len(output) == 0 {
		t.Fatalf("no output items: %v", obj["output"])
	}
	reasoning, ok := output[0].(map[string]any)
	if !ok || reasoning["type"] != "reasoning" {
		t.Fatalf("output[0] = %+v, want a reasoning item (leads, matching OpenAI ordering)", output[0])
	}
	r := parity.Compare("responses output[0] (reasoning) vs oracle `OutputItemReasoning`", reasoning, componentSchema(openapi, "OutputItemReasoning"))
	assertRatchet(t, r, nil)
}

// ── streaming event parity ────────────────────────────────────────────────────────────────

// readSSEResponsesParityEvents decodes an SSE body into its `data:` event payloads (excluding
// [DONE]), each as a generic map.
func readSSEResponsesParityEvents(t *testing.T, body io.Reader) []map[string]any {
	t.Helper()
	var events []map[string]any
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
		var m map[string]any
		if err := json.Unmarshal([]byte(payload), &m); err != nil {
			t.Fatalf("decode SSE event %q: %v", payload, err)
		}
		events = append(events, m)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan SSE: %v", err)
	}
	return events
}

// TestResponses_StreamEnvelopeParity drives a real metered STREAMING POST /responses and, for
// EVERY emitted event, asserts its `type` is a member of the oracle's StreamEvents discriminator
// set (read from the captured fixture, not hardcoded) and its payload conforms to that event
// type's own oracle component schema. It additionally recurses into the two events that carry a
// nested oracle object (response.completed's `response` vs OpenResponsesResult using the SAME
// ratchet baseline as the non-stream envelope test; response.output_item.added's `item` vs
// OutputMessage), mirroring chat_parity_test.go's TestChat_StreamEnvelopeParity.
func TestResponses_StreamEnvelopeParity(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}
	doc := loadRawOpenAPI(t)
	eventComponent := streamEventComponent(t, doc)

	_, srv := responsesServer(t)
	resp := responsesParityPost(t, srv, `{"model":"`+metertest.DefaultModel+`","input":"hello parity stream","stream":true}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("stream Content-Type = %q, want text/event-stream", ct)
	}

	events := readSSEResponsesParityEvents(t, resp.Body)
	if len(events) == 0 {
		t.Fatal("stream carried no events")
	}

	seenTypes := map[string]bool{}
	var sawCompleted, sawMessageAdded bool
	for i, e := range events {
		evtType, _ := e["type"].(string)
		if evtType == "" {
			t.Fatalf("event[%d] has no `type`: %+v", i, e)
		}
		seenTypes[evtType] = true
		component, ok := eventComponent[evtType]
		if !ok {
			t.Fatalf("event[%d] type %q is not in the oracle StreamEvents discriminator set at all — divergent event type", i, evtType)
		}
		r := parity.Compare("SSE event "+evtType+" vs oracle `"+component+"`", e, componentSchema(openapi, component))
		assertRatchet(t, r, nil)

		if evtType == "response.completed" {
			sawCompleted = true
			response, ok := e["response"].(map[string]any)
			if !ok {
				t.Fatalf("response.completed missing `response` envelope: %+v", e)
			}
			rr := parity.Compare("response.completed.response vs oracle `OpenResponsesResult`", response, componentSchema(openapi, "OpenResponsesResult"))
			assertRatchet(t, rr, acceptedResponsesResultMissing)
		}
		if evtType == "response.output_item.added" {
			item, ok := e["item"].(map[string]any)
			if ok && item["type"] == "message" {
				sawMessageAdded = true
				ri := parity.Compare("response.output_item.added.item(message) vs oracle `OutputMessage`", item, componentSchema(openapi, "OutputMessage"))
				assertRatchet(t, ri, nil)
			}
		}
	}
	if !sawCompleted {
		t.Fatal("stream never emitted response.completed")
	}
	if !sawMessageAdded {
		t.Fatal("stream never emitted response.output_item.added(message)")
	}

	// Sanity: the full standard text sequence's event types were all recognized (defends
	// against a vacuously-passing loop if the stream emitted nothing but response.created).
	for _, want := range []string{
		"response.created", "response.in_progress", "response.output_item.added",
		"response.content_part.added", "response.output_text.delta", "response.output_text.done",
		"response.content_part.done", "response.output_item.done", "response.completed",
	} {
		if !seenTypes[want] {
			t.Errorf("stream never emitted %q", want)
		}
	}
}
