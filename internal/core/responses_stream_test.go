package core_test

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// responses_stream_test.go proves the Responses API O2 surface (freerouter-acf): stream:true drives
// the SAME metered streamMetered loop as chat/legacy streaming (reserve/settle/release/fallback
// byte-identical), rendering the `response.*` SSE event protocol instead of chat.completion.chunk
// fragments. Event field names are sourced from test/oracle/openrouter/openapi.json's StreamEvents
// discriminator schemas (OpenResponsesCreatedEvent, StreamEventsResponseOutputItemAdded,
// ContentPartAddedEvent, TextDeltaEvent, FunctionCallArgsDeltaEvent, StreamEventsResponseCompleted, …).

// responsesStreamPost POSTs a streaming Responses request and returns the raw response (caller
// reads/closes the body).
func responsesStreamPost(t *testing.T, srv *httptest.Server, body string) *http.Response {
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

// readSSEResponsesEvents decodes an SSE body into its `data:` event payloads (excluding [DONE]),
// each as a generic map so a test can assert on `type`/`sequence_number`/whatever fields it needs
// without a typed decoder per event kind.
func readSSEResponsesEvents(t *testing.T, body io.Reader) []map[string]any {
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

func eventTypes(events []map[string]any) []string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i], _ = e["type"].(string)
	}
	return out
}

// assertMonotonicSeq fails unless every event's sequence_number strictly increases.
func assertMonotonicSeq(t *testing.T, events []map[string]any) {
	t.Helper()
	prev := -1.0
	for i, e := range events {
		seq, ok := e["sequence_number"].(float64)
		if !ok {
			t.Fatalf("event[%d] type=%v missing sequence_number", i, e["type"])
		}
		if seq <= prev {
			t.Fatalf("event[%d] type=%v sequence_number=%v not strictly increasing after %v", i, e["type"], seq, prev)
		}
		prev = seq
	}
}

// responsesStreamOK is a scripted stream: a role-only chunk, two content chunks ("hello"+" world"),
// then a terminal usage chunk — the O2 text sequence fixture.
func responsesStreamOK(pt, ct int) func(sink func(adapter.ChatChunk) error) error {
	return func(sink func(adapter.ChatChunk) error) error {
		_ = sink(adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{Role: "assistant"}}}})
		_ = sink(adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{Content: "hello"}}}})
		_ = sink(adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{Content: " world"}}}})
		_ = sink(adapter.ChatChunk{Usage: &adapter.Usage{PromptTokens: pt, CompletionTokens: ct, TotalTokens: pt + ct}})
		return nil
	}
}

// responsesStreamToolCall is a scripted stream carrying a single streamed tool call: the first
// partial names the call (get_weather, call_abc), later partials stream the arguments in
// fragments, mirroring OpenAI's streamed tool_calls delta convention.
func responsesStreamToolCall(pt, ct int) func(sink func(adapter.ChatChunk) error) error {
	return func(sink func(adapter.ChatChunk) error) error {
		_ = sink(adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{Role: "assistant"}}}})
		_ = sink(adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{
			ToolCalls: json.RawMessage(`[{"index":0,"id":"call_abc","type":"function","function":{"name":"get_weather","arguments":""}}]`),
		}}}})
		_ = sink(adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{
			ToolCalls: json.RawMessage(`[{"index":0,"function":{"arguments":"{\"city\":"}}]`),
		}}}})
		_ = sink(adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{
			ToolCalls: json.RawMessage(`[{"index":0,"function":{"arguments":"\"Paris\"}"}}]`),
		}}}})
		_ = sink(adapter.ChatChunk{Usage: &adapter.Usage{PromptTokens: pt, CompletionTokens: ct, TotalTokens: pt + ct}})
		return nil
	}
}

// TestResponsesStream_FullEventSequence: a metered streaming POST /responses over a fake
// multi-chunk upstream emits the FULL ordered response.* event sequence with monotonic
// sequence_number, and response.completed carries the SETTLED cost/is_byok — the ledger debited
// exactly once.
func TestResponsesStream_FullEventSequence(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, streamFn: responsesStreamOK(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary)

	start := f.TerminusBalanceMicro(t)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	resp := responsesStreamPost(t, srv, `{"model":"`+fbModel+`","input":"hello nested metered world","stream":true}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	events := readSSEResponsesEvents(t, resp.Body)
	assertMonotonicSeq(t, events)

	want := []string{
		"response.created", "response.in_progress",
		"response.output_item.added", "response.content_part.added",
		"response.output_text.delta", "response.output_text.delta",
		"response.output_text.done", "response.content_part.done", "response.output_item.done",
		"response.completed",
	}
	got := eventTypes(events)
	if len(got) != len(want) {
		t.Fatalf("event sequence = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event[%d] = %q, want %q (full sequence: %v)", i, got[i], want[i], got)
		}
	}

	completed := events[len(events)-1]
	response, _ := completed["response"].(map[string]any)
	if response == nil {
		t.Fatalf("response.completed missing `response` envelope: %+v", completed)
	}
	if response["status"] != "completed" {
		t.Fatalf("completed response.status = %v, want completed", response["status"])
	}
	usage, _ := response["usage"].(map[string]any)
	if usage == nil || usage["cost"] != costUSD(primaryPrice) {
		t.Fatalf("completed usage.cost = %v, want %v", usage["cost"], costUSD(primaryPrice))
	}
	if usage["is_byok"] != false {
		t.Fatalf("completed usage.is_byok = %v, want false", usage["is_byok"])
	}
	output, _ := response["output"].([]any)
	if len(output) != 1 {
		t.Fatalf("completed output len = %d, want 1", len(output))
	}
	msg, _ := output[0].(map[string]any)
	content, _ := msg["content"].([]any)
	part, _ := content[0].(map[string]any)
	if part["text"] != "hello world" {
		t.Fatalf("completed message text = %v, want %q", part["text"], "hello world")
	}

	// Metered exactly once, at the served endpoint's price (invariants #1/#3).
	if primary.callCount() != 1 {
		t.Fatalf("primary calls = %d, want 1", primary.callCount())
	}
	recorded := f.Runtime.RecordedEvents()
	if len(recorded) != 1 || recorded[0].Provider != primaryVendor {
		t.Fatalf("settled = %+v, want one event vendor=%s", recorded, primaryVendor)
	}
	wantMicro := int64(costUSD(primaryPrice) * 1_000_000)
	if got := start - f.TerminusBalanceMicro(t); got != wantMicro {
		t.Fatalf("wallet delta = %d micro, want %d (exactly one settle)", got, wantMicro)
	}
}

// TestResponsesStream_ConfigEcho: the streaming response.completed envelope echoes the same nine
// request-config fields as the non-stream envelope (freerouter-991) — the streaming builder
// (buildFinalResult) shares echoRequestConfig with the non-stream path (toResponsesResult), so this
// guards against the two builders drifting apart.
func TestResponsesStream_ConfigEcho(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, streamFn: responsesStreamOK(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	body := `{"model":"` + fbModel + `","input":"hello","stream":true,` +
		`"temperature":0.5,"parallel_tool_calls":false,` +
		`"tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}],` +
		`"tool_choice":"required"}`
	resp := responsesStreamPost(t, srv, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	events := readSSEResponsesEvents(t, resp.Body)

	completed := events[len(events)-1]
	response, _ := completed["response"].(map[string]any)
	if response == nil {
		t.Fatalf("response.completed missing `response` envelope: %+v", completed)
	}
	if response["temperature"] != 0.5 {
		t.Fatalf("completed response.temperature = %v, want 0.5", response["temperature"])
	}
	if v, present := response["top_p"]; !present || v != nil {
		t.Fatalf("completed response.top_p = %v (present=%v), want null (unset)", v, present)
	}
	if response["parallel_tool_calls"] != false {
		t.Fatalf("completed response.parallel_tool_calls = %v, want false", response["parallel_tool_calls"])
	}
	tools, _ := response["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("completed response.tools = %v, want one echoed tool", response["tools"])
	}
	if response["tool_choice"] != "required" {
		t.Fatalf("completed response.tool_choice = %v, want %q", response["tool_choice"], "required")
	}
}

// TestResponsesStream_ToolCall: a streaming tool-call upstream yields a function_call output
// item (response.output_item.added) plus response.function_call_arguments.delta/.done events
// assembling the streamed arguments, metered exactly once.
func TestResponsesStream_ToolCall(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, streamFn: responsesStreamToolCall(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary)

	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	body := `{"model":"` + fbModel + `","input":[{"type":"message","role":"user","content":"weather in Paris?"}],` +
		`"tools":[{"type":"function","name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}],"stream":true}`
	resp := responsesStreamPost(t, srv, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	events := readSSEResponsesEvents(t, resp.Body)
	assertMonotonicSeq(t, events)

	var added, done bool
	var deltaCount int
	var argsAssembled strings.Builder
	for _, e := range events {
		switch e["type"] {
		case "response.output_item.added":
			item, _ := e["item"].(map[string]any)
			if item["type"] == "function_call" {
				added = true
				if item["name"] != "get_weather" || item["call_id"] != "call_abc" {
					t.Fatalf("output_item.added(function_call) = %+v, want name=get_weather call_id=call_abc", item)
				}
			}
		case "response.function_call_arguments.delta":
			deltaCount++
			argsAssembled.WriteString(e["delta"].(string))
		case "response.function_call_arguments.done":
			done = true
			if !strings.Contains(e["arguments"].(string), "Paris") {
				t.Fatalf("function_call_arguments.done.arguments = %v, want it to contain Paris", e["arguments"])
			}
		}
	}
	if !added {
		t.Fatal("no response.output_item.added(function_call) event")
	}
	if deltaCount != 2 {
		t.Fatalf("function_call_arguments.delta count = %d, want 2", deltaCount)
	}
	if !done {
		t.Fatal("no response.function_call_arguments.done event")
	}
	if !strings.Contains(argsAssembled.String(), "Paris") {
		t.Fatalf("assembled arguments = %q, want it to contain Paris", argsAssembled.String())
	}

	completed := events[len(events)-1]
	if completed["type"] != "response.completed" {
		t.Fatalf("last event type = %v, want response.completed", completed["type"])
	}
	response, _ := completed["response"].(map[string]any)
	output, _ := response["output"].([]any)
	var fc map[string]any
	for _, it := range output {
		m, _ := it.(map[string]any)
		if m["type"] == "function_call" {
			fc = m
		}
	}
	if fc == nil {
		t.Fatalf("completed output has no function_call item: %+v", output)
	}
	if !strings.Contains(fc["arguments"].(string), "Paris") {
		t.Fatalf("completed function_call.arguments = %v, want it to contain Paris", fc["arguments"])
	}

	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("events = %d, want 1 (metered once)", n)
	}
}

// responsesStreamReasoning is a scripted stream that interleaves incremental reasoning
// fragments (the OpenRouter long-tail `reasoning` delta field) with ordinary content, mirroring
// how a reasoning-capable model streams: reasoning text first, then the final answer.
func responsesStreamReasoning(pt, ct int) func(sink func(adapter.ChatChunk) error) error {
	return func(sink func(adapter.ChatChunk) error) error {
		_ = sink(adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{Role: "assistant"}}}})
		_ = sink(adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{Extra: map[string]any{"reasoning": "thinking"}}}}})
		_ = sink(adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{Extra: map[string]any{"reasoning": " it over"}}}}})
		_ = sink(adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{Content: "42"}}}})
		_ = sink(adapter.ChatChunk{Usage: &adapter.Usage{PromptTokens: pt, CompletionTokens: ct, TotalTokens: pt + ct}})
		return nil
	}
}

// TestResponsesStream_Reasoning: a streaming upstream that relays incremental reasoning
// fragments emits response.output_item.added(reasoning) once (on the first fragment), then
// response.reasoning_text.delta per fragment, then — at stream end —
// response.reasoning_text.done carrying the FULL assembled reasoning text, and the completed
// result's output leads with the reasoning item (matching the non-stream ordering), metered
// exactly once.
func TestResponsesStream_Reasoning(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, streamFn: responsesStreamReasoning(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary)

	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	resp := responsesStreamPost(t, srv, `{"model":"`+fbModel+`","input":"work it out","stream":true}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	events := readSSEResponsesEvents(t, resp.Body)
	assertMonotonicSeq(t, events)

	var addedReasoning bool
	var deltaCount int
	var deltaAssembled strings.Builder
	var doneText string
	var sawDone bool
	reasoningOutIdx := -1
	messageOutIdx := -1
	for _, e := range events {
		switch e["type"] {
		case "response.output_item.added":
			item, _ := e["item"].(map[string]any)
			if item["type"] == "reasoning" {
				addedReasoning = true
				reasoningOutIdx = int(e["output_index"].(float64))
			}
			if item["type"] == "message" {
				messageOutIdx = int(e["output_index"].(float64))
			}
		case "response.reasoning_text.delta":
			deltaCount++
			deltaAssembled.WriteString(e["delta"].(string))
		case "response.reasoning_text.done":
			sawDone = true
			doneText = e["text"].(string)
		}
	}
	if !addedReasoning {
		t.Fatal("no response.output_item.added(reasoning) event")
	}
	if deltaCount != 2 {
		t.Fatalf("response.reasoning_text.delta count = %d, want 2", deltaCount)
	}
	if deltaAssembled.String() != "thinking it over" {
		t.Fatalf("assembled reasoning deltas = %q, want %q", deltaAssembled.String(), "thinking it over")
	}
	if !sawDone {
		t.Fatal("no response.reasoning_text.done event")
	}
	if doneText != "thinking it over" {
		t.Fatalf("response.reasoning_text.done.text = %q, want %q", doneText, "thinking it over")
	}
	if reasoningOutIdx < 0 || messageOutIdx < 0 || reasoningOutIdx >= messageOutIdx {
		t.Fatalf("reasoning output_index (%d) must precede message output_index (%d)", reasoningOutIdx, messageOutIdx)
	}

	completed := events[len(events)-1]
	if completed["type"] != "response.completed" {
		t.Fatalf("last event = %v, want response.completed", completed["type"])
	}
	response, _ := completed["response"].(map[string]any)
	output, _ := response["output"].([]any)
	if len(output) != 2 {
		t.Fatalf("completed output len = %d, want 2 (reasoning then message)", len(output))
	}
	reasoningItem, _ := output[0].(map[string]any)
	if reasoningItem["type"] != "reasoning" {
		t.Fatalf("completed output[0].type = %v, want reasoning (leads, matching non-stream ordering)", reasoningItem["type"])
	}
	rcontent, _ := reasoningItem["content"].([]any)
	rpart, _ := rcontent[0].(map[string]any)
	if rpart["text"] != "thinking it over" {
		t.Fatalf("completed reasoning content text = %v, want %q", rpart["text"], "thinking it over")
	}
	msgItem, _ := output[1].(map[string]any)
	if msgItem["type"] != "message" {
		t.Fatalf("completed output[1].type = %v, want message", msgItem["type"])
	}

	if primary.callCount() != 1 {
		t.Fatalf("primary calls = %d, want 1", primary.callCount())
	}
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("recorded events = %d, want 1 (metered once)", n)
	}
}

// TestResponsesStream_FallbackBeforeContent: primary's stream dies BEFORE any content — the
// router re-routes to backup on the SAME reservation (§3.3 unchanged). The client sees exactly
// ONE response.created (ensureStarted is idempotent across attempts), backup's content streams,
// and response.completed carries BACKUP's settled cost — exactly one ledger debit (no
// double-charge).
func TestResponsesStream_FallbackBeforeContent(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, streamFn: streamFailBeforeContent(primaryVendor, 503)}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)} // default stream: role+"hello"+usage
	cat := fbCatalog(t, primary, backup)

	start := f.TerminusBalanceMicro(t)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	body := `{"model":"` + fbModel + `","input":"hello nested metered world","stream":true,"provider":{"order":["` +
		primaryVendor + `","` + backupVendor + `"]}}`
	resp := responsesStreamPost(t, srv, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	events := readSSEResponsesEvents(t, resp.Body)
	assertMonotonicSeq(t, events)

	types := eventTypes(events)
	createdCount := 0
	sawContent := false
	for i, ty := range types {
		if ty == "response.created" {
			createdCount++
		}
		if ty == "response.output_text.delta" && events[i]["delta"] == "hello" {
			sawContent = true
		}
	}
	if createdCount != 1 {
		t.Fatalf("response.created count = %d, want 1 (no duplicate on fallback retry): %v", createdCount, types)
	}
	if !sawContent {
		t.Fatalf("client never saw backup's content: %v", types)
	}
	last := events[len(events)-1]
	if last["type"] != "response.completed" {
		t.Fatalf("last event = %v, want response.completed", last["type"])
	}
	response, _ := last["response"].(map[string]any)
	usage, _ := response["usage"].(map[string]any)
	if usage["cost"] != costUSD(backupPrice) {
		t.Fatalf("settled cost = %v, want %v (backup's price)", usage["cost"], costUSD(backupPrice))
	}

	if primary.callCount() != 1 || backup.callCount() != 1 {
		t.Fatalf("calls: primary=%d backup=%d, want 1/1", primary.callCount(), backup.callCount())
	}
	recorded := f.Runtime.RecordedEvents()
	if len(recorded) != 1 || recorded[0].Provider != backupVendor {
		t.Fatalf("settled = %+v, want exactly one event vendor=%s (no double-charge)", recorded, backupVendor)
	}
	wantMicro := int64(costUSD(backupPrice) * 1_000_000)
	if got := start - f.TerminusBalanceMicro(t); got != wantMicro {
		t.Fatalf("wallet delta = %d, want %d (one settle at backup price)", got, wantMicro)
	}
}

// TestResponsesStream_CommittedAfterContent_NoDoubleCharge: primary flushes CONTENT then dies
// with no usage reported. The stream is COMMITTED (§3.3) — the router must NOT fall back to
// backup, must fully Release the reservation (nothing billed: partial delivery isn't chargeable),
// and must never emit response.completed (that would imply a settled/served result that never
// happened). This is the Responses-surface instance of the partial-stream-commit invariant
// (fallback_test.go's TestStreamFallback_AfterContentCommits) — same streamMetered code path,
// proven again through the Responses encoder.
func TestResponsesStream_CommittedAfterContent_NoDoubleCharge(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, streamFn: streamContentThenFail(primaryVendor)}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)

	start := f.TerminusBalanceMicro(t)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	body := `{"model":"` + fbModel + `","input":"hello nested metered world","stream":true,"provider":{"order":["` +
		primaryVendor + `","` + backupVendor + `"]}}`
	resp := responsesStreamPost(t, srv, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (SSE already committed)", resp.StatusCode)
	}
	events := readSSEResponsesEvents(t, resp.Body)

	sawPartial := false
	for _, e := range events {
		if e["type"] == "response.output_text.delta" && strings.Contains(e["delta"].(string), "partial") {
			sawPartial = true
		}
		if e["type"] == "response.completed" {
			t.Fatal("response.completed was emitted after a mid-stream commit with no usage — implies a settle that never happened (double-charge risk)")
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
