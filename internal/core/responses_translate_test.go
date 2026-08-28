package core_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// responses_translate_test.go proves the Responses O3 translation paths that O1/O2 touched but
// never asserted the WIRE SHAPE of (freerouter-d5d): tool_choice reshape, tools flat→nested,
// text.format json_schema→response_format (incl. structured.go strict validation actually
// firing), multimodal input_image→image_url (incl. multimodal.go validation actually firing),
// and reasoning (input skip, non-stream OutputItemReasoning egress, streaming reasoning_text
// events). Each reuses the existing metertest/fake-upstream harness (fbEnv/fbCatalog/fbHandler,
// capturingProvider from structured_output_test.go, fakeProvider from fallback_test.go) so
// metering is proven intact (settled exactly once) alongside the shape.

// responsesStructuredEnv mirrors structuredEnv (structured_output_test.go): a single-vendor
// fixture (no fallback candidate) with the real core handler over the linked meter.
func responsesStructuredEnv(t *testing.T, p *capturingProvider) (*metertest.Fixture, *httptest.Server) {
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

// ── tool_choice reshape ─────────────────────────────────────────────────────────────────────

// TestResponsesTranslate_ToolChoiceString: the Responses string forms ("auto"/"required") pass
// through to the chat tool_choice unchanged — reaching the upstream verbatim.
func TestResponsesTranslate_ToolChoiceString(t *testing.T) {
	for _, tc := range []string{"auto", "required", "none"} {
		t.Run(tc, func(t *testing.T) {
			p := &capturingProvider{vendor: primaryVendor, content: "ok"}
			f, srv := responsesStructuredEnv(t, p)

			body, _ := json.Marshal(map[string]any{
				"model": fbModel, "input": "hi", "provider": map[string]any{"order": []string{primaryVendor}},
				"tool_choice": tc,
			})
			resp := responsesPost(t, srv, string(body))
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			if got := string(p.gotReq.ToolChoice); got != `"`+tc+`"` {
				t.Fatalf("upstream tool_choice = %s, want %q verbatim", got, tc)
			}
			if n := len(f.Runtime.RecordedEvents()); n != 1 {
				t.Fatalf("recorded events = %d, want 1", n)
			}
		})
	}
}

// TestResponsesTranslate_ToolChoiceFunctionObject: the Responses object form
// {type:"function",name} reshapes to the chat {type:"function",function:{name}} at the upstream.
func TestResponsesTranslate_ToolChoiceFunctionObject(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: "ok"}
	f, srv := responsesStructuredEnv(t, p)

	body, _ := json.Marshal(map[string]any{
		"model": fbModel, "input": "hi", "provider": map[string]any{"order": []string{primaryVendor}},
		"tool_choice": map[string]any{"type": "function", "name": "get_weather"},
	})
	resp := responsesPost(t, srv, string(body))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var got struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(p.gotReq.ToolChoice, &got); err != nil {
		t.Fatalf("upstream tool_choice not decodable: %v (raw %s)", err, p.gotReq.ToolChoice)
	}
	if got.Type != "function" || got.Function.Name != "get_weather" {
		t.Fatalf("upstream tool_choice = %+v, want type=function function.name=get_weather", got)
	}
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("recorded events = %d, want 1", n)
	}
}

// ── tools flat→nested reshape ──────────────────────────────────────────────────────────────

// TestResponsesTranslate_ToolsFlatToNested: the Responses FLAT function tool
// {type:"function",name,parameters} reshapes to the chat NESTED
// {type:"function",function:{name,parameters}} at the upstream wire.
func TestResponsesTranslate_ToolsFlatToNested(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: "ok"}
	f, srv := responsesStructuredEnv(t, p)

	body, _ := json.Marshal(map[string]any{
		"model": fbModel, "input": "weather?", "provider": map[string]any{"order": []string{primaryVendor}},
		"tools": []map[string]any{{
			"type": "function", "name": "get_weather",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
		}},
	})
	resp := responsesPost(t, srv, string(body))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var tools []struct {
		Type     string `json:"type"`
		Function struct {
			Name       string         `json:"name"`
			Parameters map[string]any `json:"parameters"`
		} `json:"function"`
	}
	if err := json.Unmarshal(p.gotReq.Tools, &tools); err != nil {
		t.Fatalf("upstream tools not decodable: %v (raw %s)", err, p.gotReq.Tools)
	}
	if len(tools) != 1 {
		t.Fatalf("upstream tools len = %d, want 1", len(tools))
	}
	if tools[0].Type != "function" || tools[0].Function.Name != "get_weather" {
		t.Fatalf("upstream tools[0] = %+v, want type=function function.name=get_weather (NESTED shape)", tools[0])
	}
	props, _ := tools[0].Function.Parameters["properties"].(map[string]any)
	if props == nil || props["city"] == nil {
		t.Fatalf("upstream tools[0].function.parameters = %+v, want the relayed JSON schema", tools[0].Function.Parameters)
	}
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("recorded events = %d, want 1", n)
	}
}

// ── text.format json_schema → response_format (structured.go strict validation) ─────────────

// responsesJSONSchemaBody builds a Responses request carrying text.format=json_schema with the
// given top-level required key, mirroring structured_output_test.go's strictSchemaBody.
func responsesJSONSchemaBody(requiredKey string, strict bool) string {
	req := map[string]any{
		"model": fbModel, "input": "give me json",
		"provider": map[string]any{"order": []string{primaryVendor}},
		"text": map[string]any{
			"format": map[string]any{
				"type":   "json_schema",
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

// TestResponsesTranslate_TextFormatJSONSchema_ForwardsAndPasses: text.format json_schema
// reshapes onto the chat NESTED response_format ({type,json_schema:{name,strict,schema}}) —
// forwarded verbatim to the upstream — and a conforming reply serves 200 with the output_text
// carrying the served JSON string, metered exactly once.
func TestResponsesTranslate_TextFormatJSONSchema_ForwardsAndPasses(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: `{"answer":"42"}`}
	f, srv := responsesStructuredEnv(t, p)

	resp := responsesPost(t, srv, responsesJSONSchemaBody("answer", true))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (valid JSON conforms)", resp.StatusCode)
	}
	var rf struct {
		Type       string `json:"type"`
		JSONSchema struct {
			Name   string `json:"name"`
			Strict bool   `json:"strict"`
		} `json:"json_schema"`
	}
	if err := json.Unmarshal(p.gotReq.ResponseFormat, &rf); err != nil {
		t.Fatalf("upstream response_format not decodable: %v (raw %s)", err, p.gotReq.ResponseFormat)
	}
	if rf.Type != "json_schema" || !rf.JSONSchema.Strict || rf.JSONSchema.Name != "answer_schema" {
		t.Fatalf("upstream response_format = %+v, want type=json_schema strict=true name=answer_schema (NESTED shape)", rf)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	output, _ := out["output"].([]any)
	msg, _ := output[0].(map[string]any)
	content, _ := msg["content"].([]any)
	part, _ := content[0].(map[string]any)
	if part["text"] != `{"answer":"42"}` {
		t.Fatalf("output_text = %v, want the served JSON string verbatim", part["text"])
	}
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("recorded events = %d, want 1", n)
	}
}

// TestResponsesTranslate_TextFormatJSONSchema_StrictRejectsInvalidJSON: strict text.format
// json_schema + a provider that returns non-JSON is a 502 — structured.go's existing strict
// validation fires on the Responses path exactly like the chat path. The provider still served
// (consumed tokens), so exactly one settle stands.
func TestResponsesTranslate_TextFormatJSONSchema_StrictRejectsInvalidJSON(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: "not json at all"}
	f, srv := responsesStructuredEnv(t, p)

	resp := responsesPost(t, srv, responsesJSONSchemaBody("answer", true))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (strict violation)", resp.StatusCode)
	}
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("recorded events = %d, want 1 (served content is billed even on strict violation)", n)
	}
}

// TestResponsesTranslate_TextFormatJSONSchema_StrictRejectsMissingRequiredKey: strict mode +
// valid JSON that OMITS a schema-required top-level key is a 502 (shape violation), exactly
// mirroring TestStructured_StrictRejectsMissingRequiredKey on the Responses path.
func TestResponsesTranslate_TextFormatJSONSchema_StrictRejectsMissingRequiredKey(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: `{"other":"x"}`}
	f, srv := responsesStructuredEnv(t, p)

	resp := responsesPost(t, srv, responsesJSONSchemaBody("answer", true))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (missing required key)", resp.StatusCode)
	}
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("recorded events = %d, want 1 (served content is billed even on strict violation)", n)
	}
}

// TestResponsesTranslate_TextFormatJSONSchema_MalformedRequestIs400: a text.format json_schema
// with an empty name (oracle-required on the Responses FormatJsonSchemaConfig, and the same
// invariant structured.go's parseResponseFormat enforces on the chat response_format) is a
// client 400 at ingress — before any reservation. This proves responsesTextToResponseFormat's
// reshape doesn't paper over a structurally-invalid request.
func TestResponsesTranslate_TextFormatJSONSchema_MalformedRequestIs400(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: `{"answer":"1"}`}
	f, srv := responsesStructuredEnv(t, p)

	body := `{"model":"` + fbModel + `","input":"hi","provider":{"order":["` + primaryVendor + `"]},` +
		`"text":{"format":{"type":"json_schema","name":"","schema":{"type":"object"}}}}`
	resp := responsesPost(t, srv, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (malformed json_schema config: empty name)", resp.StatusCode)
	}
	if p.gotCount != 0 {
		t.Fatalf("provider was called %d times, want 0 (rejected at ingress before egress)", p.gotCount)
	}
	if n := len(f.Runtime.RecordedEvents()); n != 0 {
		t.Fatalf("recorded events = %d, want 0 (rejected before reserve)", n)
	}
}

// TestResponsesTranslate_TextFormatJSONSchema_MalformedSchemaIs400: a text.format json_schema
// whose SCHEMA is structurally broken (a `required` that is not a string array) is a client 400
// caught at ingress — structured.go's compileSchema fires identically through the Responses
// text.format→response_format reshape.
func TestResponsesTranslate_TextFormatJSONSchema_MalformedSchemaIs400(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: `{"answer":"1"}`}
	f, srv := responsesStructuredEnv(t, p)

	body, _ := json.Marshal(map[string]any{
		"model": fbModel, "input": "hi", "provider": map[string]any{"order": []string{primaryVendor}},
		"text": map[string]any{
			"format": map[string]any{
				"type": "json_schema", "name": "answer_schema",
				"schema": map[string]any{"type": "object", "required": 42}, // required must be []string
			},
		},
	})
	resp := responsesPost(t, srv, string(body))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (malformed schema: required is not a string array)", resp.StatusCode)
	}
	if p.gotCount != 0 {
		t.Fatalf("provider was called %d times, want 0 (rejected at ingress before egress)", p.gotCount)
	}
	if n := len(f.Runtime.RecordedEvents()); n != 0 {
		t.Fatalf("recorded events = %d, want 0 (rejected before reserve)", n)
	}
}

// ── multimodal input_image → chat image_url (multimodal.go validation) ──────────────────────

// TestResponsesTranslate_MultimodalInputImage_Valid: a Responses input_image part reshapes to
// the chat {type:"image_url",image_url:{url,detail}} object at the upstream wire, and passes
// multimodal.go's ingress validation (200).
func TestResponsesTranslate_MultimodalInputImage_Valid(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: "I see a cat"}
	f, srv := responsesStructuredEnv(t, p)

	body, _ := json.Marshal(map[string]any{
		"model": fbModel, "provider": map[string]any{"order": []string{primaryVendor}},
		"input": []map[string]any{{
			"type": "message", "role": "user",
			"content": []map[string]any{
				{"type": "input_text", "text": "describe this"},
				{"type": "input_image", "image_url": "https://example.com/cat.png", "detail": "high"},
			},
		}},
	})
	resp := responsesPost(t, srv, string(body))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (valid multimodal input)", resp.StatusCode)
	}
	if len(p.gotReq.Messages) != 1 {
		t.Fatalf("upstream messages len = %d, want 1", len(p.gotReq.Messages))
	}
	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text,omitempty"`
		ImageURL *struct {
			URL    string `json:"url"`
			Detail string `json:"detail"`
		} `json:"image_url,omitempty"`
	}
	if err := json.Unmarshal(p.gotReq.Messages[0].Content, &parts); err != nil {
		t.Fatalf("upstream content not decodable as parts: %v (raw %s)", err, p.gotReq.Messages[0].Content)
	}
	if len(parts) != 2 {
		t.Fatalf("upstream content parts = %d, want 2", len(parts))
	}
	if parts[0].Type != "text" || parts[0].Text != "describe this" {
		t.Fatalf("upstream part[0] = %+v, want type=text text='describe this'", parts[0])
	}
	if parts[1].Type != "image_url" || parts[1].ImageURL == nil || parts[1].ImageURL.URL != "https://example.com/cat.png" || parts[1].ImageURL.Detail != "high" {
		t.Fatalf("upstream part[1] = %+v, want image_url object {url,detail} (chat shape)", parts[1])
	}
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("recorded events = %d, want 1", n)
	}
}

// TestResponsesTranslate_MultimodalInputImage_InvalidEmptyURL: an input_image part with an
// empty image_url is rejected by multimodal.go's existing ingress validation — a 400 BEFORE any
// reservation, exactly like the chat multimodal path.
func TestResponsesTranslate_MultimodalInputImage_InvalidEmptyURL(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: "unreachable"}
	f, srv := responsesStructuredEnv(t, p)

	body, _ := json.Marshal(map[string]any{
		"model": fbModel, "provider": map[string]any{"order": []string{primaryVendor}},
		"input": []map[string]any{{
			"type": "message", "role": "user",
			"content": []map[string]any{{"type": "input_image", "image_url": ""}},
		}},
	})
	resp := responsesPost(t, srv, string(body))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (empty image_url rejected pre-reservation)", resp.StatusCode)
	}
	if p.gotCount != 0 {
		t.Fatalf("provider was called %d times, want 0 (rejected at ingress before egress)", p.gotCount)
	}
	if n := len(f.Runtime.RecordedEvents()); n != 0 {
		t.Fatalf("recorded events = %d, want 0 (rejected before reserve)", n)
	}
}

// ── reasoning: prior-turn input skip + non-stream OutputItemReasoning egress ─────────────────

// TestResponsesTranslate_ReasoningInput_Skipped: a prior-turn `reasoning` input item has no chat
// slot and is skipped — only the message item threads into the upstream messages.
func TestResponsesTranslate_ReasoningInput_Skipped(t *testing.T) {
	p := &capturingProvider{vendor: primaryVendor, content: "ok"}
	f, srv := responsesStructuredEnv(t, p)

	body, _ := json.Marshal(map[string]any{
		"model": fbModel, "provider": map[string]any{"order": []string{primaryVendor}},
		"input": []map[string]any{
			{"type": "reasoning", "id": "r1", "summary": []any{}},
			{"type": "message", "role": "user", "content": "hello"},
		},
	})
	resp := responsesPost(t, srv, string(body))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if len(p.gotReq.Messages) != 1 {
		t.Fatalf("upstream messages len = %d, want 1 (reasoning input item skipped)", len(p.gotReq.Messages))
	}
	if string(p.gotReq.Messages[0].Content) != `"hello"` {
		t.Fatalf("upstream messages[0].content = %s, want \"hello\"", p.gotReq.Messages[0].Content)
	}
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("recorded events = %d, want 1", n)
	}
}

// responsesReasoningResp is a served completion whose message carries OpenRouter-style
// reasoning_details long-tail (Extra) alongside ordinary text content.
func responsesReasoningResp(pt, ct int) *adapter.ChatResponse {
	return &adapter.ChatResponse{
		ID: "fake-cmpl", Object: "chat.completion", Model: fbModel,
		Choices: []adapter.Choice{{
			Index: 0,
			Message: adapter.Message{
				Role:    "assistant",
				Content: adapter.TextContent("the answer"),
				Extra: map[string]any{
					"reasoning_details": []any{
						map[string]any{"type": "reasoning.text", "text": "because reasons"},
					},
				},
			},
			FinishReason: "stop",
		}},
		Usage: &adapter.Usage{PromptTokens: pt, CompletionTokens: ct, TotalTokens: pt + ct},
	}
}

// TestResponsesTranslate_ReasoningOutput_NonStream: a served message's reasoning_details
// long-tail egresses as a leading OutputItemReasoning item, followed by the assistant
// OutputMessage — metered exactly once (reasoning adds no extra billing event).
func TestResponsesTranslate_ReasoningOutput_NonStream(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatResp: responsesReasoningResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	resp := responsesPost(t, srv, `{"model":"`+fbModel+`","input":"think it through"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	output, _ := out["output"].([]any)
	if len(output) != 2 {
		t.Fatalf("output len = %d, want 2 (reasoning then message): %+v", len(output), output)
	}
	reasoning, _ := output[0].(map[string]any)
	if reasoning["type"] != "reasoning" {
		t.Fatalf("output[0].type = %v, want reasoning (reasoning items lead, matching OpenAI ordering)", reasoning["type"])
	}
	rcontent, _ := reasoning["content"].([]any)
	rpart, _ := rcontent[0].(map[string]any)
	if rpart["type"] != "reasoning_text" || rpart["text"] != "because reasons" {
		t.Fatalf("output[0].content[0] = %+v, want reasoning_text 'because reasons'", rpart)
	}
	msg, _ := output[1].(map[string]any)
	if msg["type"] != "message" {
		t.Fatalf("output[1].type = %v, want message", msg["type"])
	}
	mcontent, _ := msg["content"].([]any)
	mpart, _ := mcontent[0].(map[string]any)
	if mpart["text"] != "the answer" {
		t.Fatalf("output[1] text = %v, want 'the answer'", mpart["text"])
	}
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("recorded events = %d, want 1 (reasoning adds no extra billing event)", n)
	}
}
