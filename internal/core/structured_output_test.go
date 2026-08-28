package core_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// structured_output_test.go proves parity epic #4 structured-outputs handling: the strict
// json_schema response_format is (1) validated for shape at ingress (client 400 on malformed,
// pre-metering), (2) forwarded verbatim to the upstream, and (3) validated for strict
// conformance post-settle (valid JSON + top-level required keys). Non-strict json_schema stays
// pure passthrough. All of this reuses the real core handler + linked meter.

// capturingProvider records the request it received so a test can prove response_format was
// forwarded verbatim, and returns a scripted content string.
type capturingProvider struct {
	vendor   string
	content  string // the assistant message content (a JSON STRING value, for structured tests)
	gotReq   adapter.ChatRequest
	gotCount int
}

func (p *capturingProvider) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:         p.vendor,
		DisplayName:  p.vendor,
		Auth:         adapter.Auth{Scheme: "bearer"},
		OpenAICompat: adapter.OpenAICompat{ChatCompletionsPath: "/v1/chat/completions", Streaming: "sse"},
	}
}

func (p *capturingProvider) Models(context.Context) ([]adapter.Model, error) {
	return []adapter.Model{{ID: fbModel, CanonicalSlug: fbModel, Name: fbModel, ContextLength: 8192}}, nil
}

func (p *capturingProvider) Chat(_ context.Context, req adapter.ChatRequest) (adapter.ChatResponse, error) {
	p.gotCount++
	p.gotReq = req
	return adapter.ChatResponse{
		ID: "cap", Object: "chat.completion", Model: fbModel,
		Choices: []adapter.Choice{{
			Index:        0,
			Message:      adapter.Message{Role: "assistant", Content: adapter.TextContent(p.content)},
			FinishReason: "stop",
		}},
		Usage: &adapter.Usage{PromptTokens: fbPromptTok, CompletionTokens: fbComplTok, TotalTokens: fbPromptTok + fbComplTok},
	}, nil
}

func (p *capturingProvider) ChatStream(_ context.Context, req adapter.ChatRequest, sink func(adapter.ChatChunk) error) error {
	p.gotCount++
	p.gotReq = req
	_ = sink(adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{Content: p.content}}}})
	_ = sink(adapter.ChatChunk{Usage: &adapter.Usage{PromptTokens: fbPromptTok, CompletionTokens: fbComplTok, TotalTokens: fbPromptTok + fbComplTok}})
	return nil
}

var _ adapter.Provider = (*capturingProvider)(nil)

// strictSchemaBody builds a request carrying a strict json_schema response_format with the
// given top-level required key.
func strictSchemaBody(requiredKey string, strict bool) string {
	req := map[string]any{
		"model":    fbModel,
		"messages": []map[string]any{{"role": "user", "content": "give me json"}},
		"provider": map[string]any{"order": []string{primaryVendor}},
		"response_format": map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name":   "answer_schema",
				"strict": strict,
				"schema": map[string]any{
					"type":     "object",
					"required": []string{requiredKey},
					"properties": map[string]any{
						requiredKey: map[string]any{"type": "string"},
					},
				},
			},
		},
	}
	b, _ := json.Marshal(req)
	return string(b)
}

func structuredEnv(t *testing.T, p *capturingProvider) (*metertest.Fixture, *httptest.Server) {
	t.Helper()
	f := metertest.New(t)
	f.Runtime.SetPrice(fbModel, primaryPrice)
	f.Runtime.SetPrice(primaryVendor+"|"+fbModel, primaryPrice)
	f.Runtime.SetOperatorCredential(primaryVendor, "sk-primary")
	cat := fbCatalog(t, p)
	srv := httptest.NewServer(fbHandler(f, cat))
	t.Cleanup(srv.Close)
	return f, srv
}

// TestStructured_ForwardsFlagAndPassesValidJSON: a strict json_schema request forwards the
// response_format verbatim to the upstream AND, when the provider returns conforming JSON,
// succeeds with a normal 200.
func TestStructured_ForwardsFlagAndPassesValidJSON(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: `{"answer":"42"}`}
	_, srv := structuredEnv(t, p)

	resp := fbPost(t, srv, strictSchemaBody("answer", true))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (valid JSON conforms)", resp.StatusCode)
	}
	// response_format forwarded verbatim, strict flag intact.
	if len(p.gotReq.ResponseFormat) == 0 {
		t.Fatal("upstream did not receive response_format (not forwarded)")
	}
	var rf struct {
		Type       string `json:"type"`
		JSONSchema struct {
			Name   string `json:"name"`
			Strict bool   `json:"strict"`
		} `json:"json_schema"`
	}
	if err := json.Unmarshal(p.gotReq.ResponseFormat, &rf); err != nil {
		t.Fatalf("forwarded response_format not decodable: %v", err)
	}
	if rf.Type != "json_schema" || !rf.JSONSchema.Strict || rf.JSONSchema.Name != "answer_schema" {
		t.Fatalf("forwarded response_format = %+v, want type=json_schema strict=true name=answer_schema", rf)
	}
}

// TestStructured_StrictRejectsInvalidJSON: strict mode + a provider that returns non-JSON is a
// 502 (the provider violated the strict contract). Tokens were still consumed, so the settle
// stands — assert exactly one billing event (metering intact).
func TestStructured_StrictRejectsInvalidJSON(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: "not json at all"}
	f, srv := structuredEnv(t, p)

	resp := fbPost(t, srv, strictSchemaBody("answer", true))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (strict violation)", resp.StatusCode)
	}
	// The provider served (consumed tokens) → exactly one settle stands; billing is unaffected.
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("recorded events = %d, want 1 (served content is billed even on strict violation)", n)
	}
}

// TestStructured_StrictRejectsMissingRequiredKey: strict mode + valid JSON that OMITS a
// schema-required top-level key is a 502 (shape violation).
func TestStructured_StrictRejectsMissingRequiredKey(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: `{"other":"x"}`}
	_, srv := structuredEnv(t, p)

	resp := fbPost(t, srv, strictSchemaBody("answer", true))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (missing required key)", resp.StatusCode)
	}
}

// TestStructured_NonStrictPassesInvalidJSON: NON-strict json_schema is pure passthrough — even
// non-JSON content returns 200 (freerouter does not enforce a schema the client did not demand).
func TestStructured_NonStrictPassesInvalidJSON(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: "not json"}
	_, srv := structuredEnv(t, p)

	resp := fbPost(t, srv, strictSchemaBody("answer", false))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (non-strict is passthrough)", resp.StatusCode)
	}
}

// TestStructured_MalformedRequestIs400: a json_schema response_format missing the required
// json_schema object is a client 400 caught at ingress — BEFORE any reservation, so no billing
// event is recorded.
func TestStructured_MalformedRequestIs400(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: `{"answer":"1"}`}
	f, srv := structuredEnv(t, p)

	body := `{"model":"` + fbModel + `","messages":[{"role":"user","content":"hi"}],` +
		`"provider":{"order":["` + primaryVendor + `"]},"response_format":{"type":"json_schema"}}`
	resp := fbPost(t, srv, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (malformed json_schema config)", resp.StatusCode)
	}
	if p.gotCount != 0 {
		t.Fatalf("provider was called %d times, want 0 (rejected at ingress before egress)", p.gotCount)
	}
	if n := len(f.Runtime.RecordedEvents()); n != 0 {
		t.Fatalf("recorded events = %d, want 0 (rejected before reserve)", n)
	}
	// Error body is the oracle-shaped envelope.
	var e map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&e)
	if _, ok := e["error"].(map[string]any); !ok {
		t.Fatalf("400 body is not the oracle {error:{...}} envelope: %v", e)
	}
}

// ── Recursive JSON-Schema validation (parity epic #4 deepening) ─────────────────────────────
//
// These prove strict validation walks the WHOLE served document, not just top-level required
// keys: nested objects, arrays of objects, enums, additionalProperties:false, type unions, and
// formats — a valid document is 200; each violation kind is a 502 post-settle; a malformed
// REQUEST schema is a 400 pre-reserve.

// customSchemaBody builds a strict json_schema request carrying an arbitrary schema.
func customSchemaBody(t *testing.T, schema map[string]any, strict bool) string {
	t.Helper()
	req := map[string]any{
		"model":    fbModel,
		"messages": []map[string]any{{"role": "user", "content": "give me json"}},
		"provider": map[string]any{"order": []string{primaryVendor}},
		"response_format": map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name":   "nested_schema",
				"strict": strict,
				"schema": schema,
			},
		},
	}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	return string(b)
}

// nestedSchema is a representative deep schema: an object with a required array of objects,
// each item carrying a required enum field, a required nested object with its own required
// key, and additionalProperties:false at both object levels.
func nestedSchema() map[string]any {
	item := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"kind", "detail"},
		"properties": map[string]any{
			"kind": map[string]any{"type": "string", "enum": []string{"a", "b", "c"}},
			"detail": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"score"},
				"properties": map[string]any{
					"score": map[string]any{"type": "integer"},
				},
			},
		},
	}
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"items"},
		"properties": map[string]any{
			"items": map[string]any{"type": "array", "items": item},
		},
	}
}

// TestStructured_RecursiveValid: a document conforming to a deep nested schema → 200.
func TestStructured_RecursiveValid(t *testing.T) {
	content := `{"items":[{"kind":"a","detail":{"score":5}},{"kind":"c","detail":{"score":9}}]}`
	p := &capturingProvider{vendor: primaryVendor, content: content}
	_, srv := structuredEnv(t, p)

	resp := fbPost(t, srv, customSchemaBody(t, nestedSchema(), true))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (document conforms to nested schema)", resp.StatusCode)
	}
}

// TestStructured_RecursiveViolations: each distinct violation kind, at depth, is a 502.
func TestStructured_RecursiveViolations(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"missing nested required", `{"items":[{"kind":"a","detail":{}}]}`},
		{"wrong type nested", `{"items":[{"kind":"a","detail":{"score":"high"}}]}`},
		{"integer given float", `{"items":[{"kind":"a","detail":{"score":1.5}}]}`},
		{"enum miss", `{"items":[{"kind":"z","detail":{"score":1}}]}`},
		{"extra key additionalProperties false (top)", `{"items":[],"extra":1}`},
		{"extra key additionalProperties false (nested)", `{"items":[{"kind":"a","detail":{"score":1},"oops":true}]}`},
		{"bad array item (not object)", `{"items":["nope"]}`},
		{"top-level missing required", `{}`},
		{"array field wrong type", `{"items":{"kind":"a"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &capturingProvider{vendor: primaryVendor, content: tc.content}
			f, srv := structuredEnv(t, p)

			resp := fbPost(t, srv, customSchemaBody(t, nestedSchema(), true))
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502 (%s)", resp.StatusCode, tc.name)
			}
			// The provider served → exactly one settle stands (billing unaffected by validation).
			if n := len(f.Runtime.RecordedEvents()); n != 1 {
				t.Fatalf("recorded events = %d, want 1 (served content billed despite strict violation)", n)
			}
		})
	}
}

// TestStructured_RecursiveNonStrictPassthrough: the SAME violating documents, under NON-strict
// json_schema, all return 200 — freerouter enforces nothing the client did not opt into.
func TestStructured_RecursiveNonStrictPassthrough(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: `{"items":[{"kind":"z"}],"extra":1}`}
	_, srv := structuredEnv(t, p)

	resp := fbPost(t, srv, customSchemaBody(t, nestedSchema(), false))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (non-strict is passthrough even for a violating doc)", resp.StatusCode)
	}
}

// TestStructured_TypeUnionAndFormat: a type UNION (["string","null"]) accepts both members, and
// a `format` gate rejects a malformed value under strict mode.
func TestStructured_TypeUnionAndFormat(t *testing.T) {
	schema := map[string]any{
		"type":     "object",
		"required": []string{"nickname", "when"},
		"properties": map[string]any{
			"nickname": map[string]any{"type": []string{"string", "null"}},
			"when":     map[string]any{"type": "string", "format": "date-time"},
		},
	}
	// null nickname + valid date-time → 200.
	okBody := customSchemaBody(t, schema, true)
	pOK := &capturingProvider{vendor: primaryVendor, content: `{"nickname":null,"when":"2026-08-22T10:00:00Z"}`}
	_, srvOK := structuredEnv(t, pOK)
	rOK := fbPost(t, srvOK, okBody)
	defer rOK.Body.Close()
	if rOK.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (null in type union + valid date-time)", rOK.StatusCode)
	}

	// bad date-time → 502.
	pBad := &capturingProvider{vendor: primaryVendor, content: `{"nickname":"x","when":"not-a-date"}`}
	_, srvBad := structuredEnv(t, pBad)
	rBad := fbPost(t, srvBad, customSchemaBody(t, schema, true))
	defer rBad.Body.Close()
	if rBad.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (bad date-time format)", rBad.StatusCode)
	}
}

// TestStructured_MalformedSchemaIs400: a json_schema whose SCHEMA is structurally broken (a
// `required` that is not a string array) is a client 400 caught at ingress — before any
// reservation, so no billing event and the provider is never called.
func TestStructured_MalformedSchemaIs400(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: `{"answer":"1"}`}
	f, srv := structuredEnv(t, p)

	// required must be an array of strings; here it is a number → malformed schema.
	badSchema := map[string]any{
		"type":     "object",
		"required": 42,
	}
	resp := fbPost(t, srv, customSchemaBody(t, badSchema, true))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (malformed schema)", resp.StatusCode)
	}
	if p.gotCount != 0 {
		t.Fatalf("provider called %d times, want 0 (rejected pre-egress)", p.gotCount)
	}
	if n := len(f.Runtime.RecordedEvents()); n != 0 {
		t.Fatalf("recorded events = %d, want 0 (rejected before reserve)", n)
	}
}

// ── STREAMING strict json_schema validation (freerouter-e42) ────────────────────────────────
//
// The stream path cannot 502 a violation the way the non-stream path does — content flushes per
// event and validation needs the whole assembled body, so by stream end the bytes are already on
// the wire. These prove the honest best-effort-DETECT semantics: a violating streamed body still
// flushes its content LIVE, then emits a TRAILING error event + [DONE], and the settle STILL
// stands (exactly one billing event). A conforming body streams clean (no error event). Non-strict
// streaming is unchanged. A malformed request schema is a 400 BEFORE the stream opens.

// strictStreamBody is strictSchemaBody with stream:true.
func strictStreamBody(requiredKey string, strict bool) string {
	var m map[string]any
	_ = json.Unmarshal([]byte(strictSchemaBody(requiredKey, strict)), &m)
	m["stream"] = true
	b, _ := json.Marshal(m)
	return string(b)
}

// sseErrorFrame decodes the SSE `data:` payloads and returns the first frame carrying an
// OpenRouter-style {error:{code,message}} body (freerouter's trailing error event), if any.
func sseErrorFrame(frames []string) (msg string, code int, found bool) {
	for _, fr := range frames {
		var f struct {
			Error *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(fr), &f); err != nil || f.Error == nil {
			continue
		}
		return f.Error.Message, f.Error.Code, true
	}
	return "", 0, false
}

// sseSawContent reports whether any streamed chunk carried a non-empty assistant content delta —
// proof the content flushed LIVE to the client (not buffered-then-dumped).
func sseSawContent(t *testing.T, frames []string) bool {
	t.Helper()
	for _, fr := range frames {
		var c struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(fr), &c); err != nil {
			continue
		}
		for _, ch := range c.Choices {
			if ch.Delta.Content != "" {
				return true
			}
		}
	}
	return false
}

// TestStructuredStream_StrictViolation_TrailingErrorEvent: a strict json_schema STREAMING request
// whose assembled body VIOLATES the schema (missing the required key) still flushes its content
// live, then emits a trailing error event + [DONE]; the settle stands (exactly one billing event).
func TestStructuredStream_StrictViolation_TrailingErrorEvent(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: `{"other":"x"}`}
	f, srv := structuredEnv(t, p)

	resp := fbPost(t, srv, strictStreamBody("answer", true))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (SSE header committed before validation)", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	frames, sawDone := readSSE(t, resp.Body)
	if !sseSawContent(t, frames) {
		t.Fatal("content was not flushed live before the error event (want live stream, not buffer-then-dump)")
	}
	msg, code, found := sseErrorFrame(frames)
	if !found {
		t.Fatalf("no trailing error event for a strict violation; frames=%v", frames)
	}
	if code != http.StatusBadGateway || !strings.Contains(msg, "strict response_format") {
		t.Fatalf("error frame = (%d, %q), want 502 + a strict-response_format message", code, msg)
	}
	if !sawDone {
		t.Fatal("stream did not terminate with [DONE] after the error event")
	}
	// The provider served (consumed tokens) → exactly one settle stands; billing unaffected.
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("recorded events = %d, want 1 (streamed content billed despite strict violation)", n)
	}
}

// TestStructuredStream_StrictConforming_CleanStream: a strict streaming request whose assembled
// body CONFORMS streams clean — no trailing error event — with [DONE] and exactly one settle.
func TestStructuredStream_StrictConforming_CleanStream(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: `{"answer":"42"}`}
	f, srv := structuredEnv(t, p)

	resp := fbPost(t, srv, strictStreamBody("answer", true))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	frames, sawDone := readSSE(t, resp.Body)
	if !sseSawContent(t, frames) {
		t.Fatal("conforming stream flushed no content")
	}
	if msg, _, found := sseErrorFrame(frames); found {
		t.Fatalf("unexpected error event on a conforming stream: %q", msg)
	}
	if !sawDone {
		t.Fatal("stream did not terminate with [DONE]")
	}
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("recorded events = %d, want 1", n)
	}
}

// TestStructuredStream_NonStrict_Unchanged: NON-strict json_schema streaming is pure passthrough —
// even a violating body streams clean with no error event (freerouter enforces nothing unopted).
func TestStructuredStream_NonStrict_Unchanged(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: `not json at all`}
	_, srv := structuredEnv(t, p)

	resp := fbPost(t, srv, strictStreamBody("answer", false))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (non-strict streaming passthrough)", resp.StatusCode)
	}
	frames, sawDone := readSSE(t, resp.Body)
	if msg, _, found := sseErrorFrame(frames); found {
		t.Fatalf("non-strict streaming emitted an error event: %q", msg)
	}
	if !sawDone {
		t.Fatal("stream did not terminate with [DONE]")
	}
}

// TestStructuredStream_MalformedSchemaIs400PreStream: a streaming request whose SCHEMA is broken
// is a client 400 caught at ingress — BEFORE the stream opens (no SSE, no reservation, no egress),
// exactly as on the non-stream path.
func TestStructuredStream_MalformedSchemaIs400PreStream(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: `{"answer":"1"}`}
	f, srv := structuredEnv(t, p)

	var m map[string]any
	_ = json.Unmarshal([]byte(customSchemaBody(t, map[string]any{"type": "object", "required": 42}, true)), &m)
	m["stream"] = true
	b, _ := json.Marshal(m)

	resp := fbPost(t, srv, string(b))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (malformed schema, pre-stream)", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct == "text/event-stream" {
		t.Fatal("a 400 must not open an SSE stream")
	}
	if p.gotCount != 0 {
		t.Fatalf("provider called %d times, want 0 (rejected pre-egress)", p.gotCount)
	}
	if n := len(f.Runtime.RecordedEvents()); n != 0 {
		t.Fatalf("recorded events = %d, want 0 (rejected before reserve)", n)
	}
}
