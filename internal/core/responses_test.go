package core_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// responses_test.go proves the Responses API surface (freerouter-650, O1): a stateless Responses
// request is translated into the chat metered path, routed + metered (ledger debited exactly once)
// exactly like a chat completion, and reshaped to the `response` envelope (object:"response", output
// items). The stateless-incompatible fields (store/previous_response_id/background) are rejected
// pre-reservation (no billing). An unmetered gateway serves a canned `response` stub.

func responsesPost(t *testing.T, srv *httptest.Server, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	return resp
}

// responsesToolResp is a served completion whose assistant turn is a chat tool_calls turn (content
// omitted) — the upstream asked to call get_weather.
func responsesToolResp(pt, ct int) *adapter.ChatResponse {
	return &adapter.ChatResponse{
		ID:     "fake-cmpl",
		Object: "chat.completion",
		Model:  fbModel,
		Choices: []adapter.Choice{{
			Index: 0,
			Message: adapter.Message{
				Role:      "assistant",
				ToolCalls: json.RawMessage(`[{"id":"call_abc","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]`),
			},
			FinishReason: "tool_calls",
		}},
		Usage: &adapter.Usage{PromptTokens: pt, CompletionTokens: ct, TotalTokens: pt + ct},
	}
}

// TestResponses_MeteredResponseShape: a Responses request routes through the metered chat path and
// returns object:"response" with a text output_text message and a usage envelope carrying the
// settled cost/is_byok — metered exactly once at the served endpoint's price.
func TestResponses_MeteredResponseShape(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary)

	start := f.TerminusBalanceMicro(t)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	resp := responsesPost(t, srv, `{"model":"`+fbModel+`","input":"hello nested metered world","max_output_tokens":16}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["object"] != "response" {
		t.Fatalf("object = %v, want response", out["object"])
	}
	if out["status"] != "completed" {
		t.Fatalf("status = %v, want completed", out["status"])
	}
	id, _ := out["id"].(string)
	if !strings.HasPrefix(id, "resp_") {
		t.Fatalf("id = %q, want resp_ prefix", id)
	}
	output, _ := out["output"].([]any)
	if len(output) != 1 {
		t.Fatalf("output len = %d, want 1", len(output))
	}
	msg, _ := output[0].(map[string]any)
	if msg["type"] != "message" || msg["role"] != "assistant" {
		t.Fatalf("output[0] = %+v, want assistant message", msg)
	}
	content, _ := msg["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content len = %d, want 1", len(content))
	}
	part, _ := content[0].(map[string]any)
	if part["type"] != "output_text" || part["text"] != "hello from fake" {
		t.Fatalf("content[0] = %+v, want output_text 'hello from fake'", part)
	}
	usage, _ := out["usage"].(map[string]any)
	if usage == nil || usage["cost"] != costUSD(primaryPrice) {
		t.Fatalf("usage.cost = %v, want %v", usage["cost"], costUSD(primaryPrice))
	}
	if usage["input_tokens"] != float64(fbPromptTok) || usage["output_tokens"] != float64(fbComplTok) {
		t.Fatalf("usage tokens = in %v/out %v, want %d/%d", usage["input_tokens"], usage["output_tokens"], fbPromptTok, fbComplTok)
	}

	// Metered exactly once at the served endpoint's price.
	if primary.callCount() != 1 {
		t.Fatalf("primary calls = %d, want 1", primary.callCount())
	}
	events := f.Runtime.RecordedEvents()
	if len(events) != 1 || events[0].Provider != primaryVendor {
		t.Fatalf("settled = %+v, want one event vendor=%s", events, primaryVendor)
	}
	wantMicro := int64(costUSD(primaryPrice) * 1_000_000)
	if got := start - f.TerminusBalanceMicro(t); got != wantMicro {
		t.Fatalf("wallet delta = %d micro, want %d (exactly one settle)", got, wantMicro)
	}
}

// TestResponses_ToolCall: a tool-calling upstream yields an OutputItemFunctionCall in the output,
// still metered exactly once.
func TestResponses_ToolCall(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatResp: responsesToolResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary)

	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	body := `{"model":"` + fbModel + `","input":[{"type":"message","role":"user","content":"weather in Paris?"}],` +
		`"tools":[{"type":"function","name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}]}`
	resp := responsesPost(t, srv, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	output, _ := out["output"].([]any)
	var fc map[string]any
	for _, it := range output {
		m, _ := it.(map[string]any)
		if m["type"] == "function_call" {
			fc = m
		}
	}
	if fc == nil {
		t.Fatalf("no function_call output item in %+v", output)
	}
	if fc["name"] != "get_weather" {
		t.Fatalf("function_call.name = %v, want get_weather", fc["name"])
	}
	if fc["call_id"] != "call_abc" {
		t.Fatalf("function_call.call_id = %v, want call_abc", fc["call_id"])
	}
	if !strings.Contains(fc["arguments"].(string), "Paris") {
		t.Fatalf("function_call.arguments = %v, want the relayed arguments", fc["arguments"])
	}
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("events = %d, want 1 (metered once)", n)
	}
}

// TestResponses_RejectStatefulFields: store!=false, a non-null previous_response_id, and
// background:true are each rejected pre-reservation (400), with NOTHING metered.
func TestResponses_RejectStatefulFields(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"store_true", `{"model":"` + fbModel + `","input":"hi","store":true}`},
		{"previous_response_id", `{"model":"` + fbModel + `","input":"hi","previous_response_id":"resp_123"}`},
		{"background", `{"model":"` + fbModel + `","input":"hi","background":true}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := metertest.New(t)
			fbEnv(t, f, true, true)
			primary := &fakeProvider{vendor: primaryVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
			cat := fbCatalog(t, primary)
			srv := httptest.NewServer(fbHandler(f, cat))
			defer srv.Close()

			resp := responsesPost(t, srv, tc.body)
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (%s rejected pre-reserve)", resp.StatusCode, tc.name)
			}
			if primary.callCount() != 0 {
				t.Fatalf("primary calls = %d, want 0 (rejected before egress)", primary.callCount())
			}
			if n := len(f.Runtime.RecordedEvents()); n != 0 {
				t.Fatalf("events = %d, want 0 (rejected before metering)", n)
			}
		})
	}
}

// TestResponses_StoreFalse_OK: store:false is the stateless-compatible value and is accepted.
func TestResponses_StoreFalse_OK(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	resp := responsesPost(t, srv, `{"model":"`+fbModel+`","input":"hi there","store":false}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (store:false is allowed)", resp.StatusCode)
	}
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("events = %d, want 1", n)
	}
}

// TestResponses_MissingInput_400: a request without input is a 400 (pre-reservation).
func TestResponses_MissingInput_400(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	cat := fbCatalog(t, &fakeProvider{vendor: primaryVendor, chatResp: goodResp(1, 1)})
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	resp := responsesPost(t, srv, `{"model":"`+fbModel+`"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (input required)", resp.StatusCode)
	}
}

// TestResponses_ConfigEcho: a request carrying all nine request-config fields (temperature/top_p/
// presence_penalty/frequency_penalty/instructions/metadata/parallel_tool_calls/tools/tool_choice)
// gets them echoed back verbatim on the response envelope (freerouter-991) — the ORIGINAL flat
// Responses tools/tool_choice shape, not the chat-nested form used internally for routing. Usage
// (cost/is_byok) stays untouched by this — it's still the settled meter value, asserted separately.
func TestResponses_ConfigEcho(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	body := `{"model":"` + fbModel + `","input":"hi",` +
		`"temperature":0.7,"top_p":0.9,"presence_penalty":0.1,"frequency_penalty":0.2,` +
		`"instructions":"be terse","metadata":{"session_id":"abc"},"parallel_tool_calls":false,` +
		`"tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}],` +
		`"tool_choice":{"type":"function","name":"get_weather"}}`
	resp := responsesPost(t, srv, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if out["temperature"] != 0.7 {
		t.Fatalf("temperature = %v, want 0.7", out["temperature"])
	}
	if out["top_p"] != 0.9 {
		t.Fatalf("top_p = %v, want 0.9", out["top_p"])
	}
	if out["presence_penalty"] != 0.1 {
		t.Fatalf("presence_penalty = %v, want 0.1", out["presence_penalty"])
	}
	if out["frequency_penalty"] != 0.2 {
		t.Fatalf("frequency_penalty = %v, want 0.2", out["frequency_penalty"])
	}
	if out["instructions"] != "be terse" {
		t.Fatalf("instructions = %v, want %q", out["instructions"], "be terse")
	}
	metadata, _ := out["metadata"].(map[string]any)
	if metadata == nil || metadata["session_id"] != "abc" {
		t.Fatalf("metadata = %v, want {session_id:abc}", out["metadata"])
	}
	if out["parallel_tool_calls"] != false {
		t.Fatalf("parallel_tool_calls = %v, want false", out["parallel_tool_calls"])
	}
	tools, _ := out["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %v, want one echoed tool", out["tools"])
	}
	tool, _ := tools[0].(map[string]any)
	if tool["type"] != "function" || tool["name"] != "get_weather" {
		t.Fatalf("tools[0] = %+v, want the ORIGINAL flat Responses tool shape (type/name at top level, not nested under `function`)", tool)
	}
	toolChoice, _ := out["tool_choice"].(map[string]any)
	if toolChoice == nil || toolChoice["type"] != "function" || toolChoice["name"] != "get_weather" {
		t.Fatalf("tool_choice = %v, want the ORIGINAL Responses form {type:function,name:get_weather}", out["tool_choice"])
	}

	// Metering invariants untouched by the echo: usage/cost/is_byok still the settled meter value.
	usage, _ := out["usage"].(map[string]any)
	if usage == nil || usage["cost"] != costUSD(primaryPrice) {
		t.Fatalf("usage.cost = %v, want %v (config echo must not touch the settled meter path)", usage["cost"], costUSD(primaryPrice))
	}
	if usage["is_byok"] != false {
		t.Fatalf("usage.is_byok = %v, want false", usage["is_byok"])
	}
}

// TestResponses_ConfigEcho_Defaults: a request that leaves all nine request-config fields unset
// gets the oracle's own defaults — null for the four nullable numeric fields + instructions +
// metadata (oracle-required, present-but-null), and the oracle example's non-null defaults for the
// three non-nullable ones: parallel_tool_calls:true, tools:[], tool_choice:"auto".
func TestResponses_ConfigEcho_Defaults(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	resp := responsesPost(t, srv, `{"model":"`+fbModel+`","input":"hi"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}

	for _, key := range []string{"temperature", "top_p", "presence_penalty", "frequency_penalty", "instructions", "metadata"} {
		v, present := out[key]
		if !present {
			t.Fatalf("%s absent from envelope, want present-but-null (oracle-required)", key)
		}
		if v != nil {
			t.Fatalf("%s = %v, want null when unset", key, v)
		}
	}
	if out["parallel_tool_calls"] != true {
		t.Fatalf("parallel_tool_calls = %v, want true (oracle default)", out["parallel_tool_calls"])
	}
	tools, ok := out["tools"].([]any)
	if !ok || len(tools) != 0 {
		t.Fatalf("tools = %v, want [] (oracle-required, non-nullable array)", out["tools"])
	}
	if out["tool_choice"] != "auto" {
		t.Fatalf("tool_choice = %v, want %q (oracle default)", out["tool_choice"], "auto")
	}
}

// TestResponses_UnmeteredStub: a gateway with no Meter/Catalog serves a canned `response` (mirrors
// the chat/text stubs) — object:"response" with an output_text message, no metering.
func TestResponses_UnmeteredStub(t *testing.T) {
	srv := httptest.NewServer(core.NewHandler(core.Config{}))
	defer srv.Close()

	resp := responsesPost(t, srv, `{"model":"acme/chat","input":"hello"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (stub)", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["object"] != "response" {
		t.Fatalf("object = %v, want response", out["object"])
	}
	output, _ := out["output"].([]any)
	if len(output) != 1 {
		t.Fatalf("stub output len = %d, want 1", len(output))
	}
	msg, _ := output[0].(map[string]any)
	content, _ := msg["content"].([]any)
	if len(content) == 0 {
		t.Fatal("stub message has no content")
	}
}
