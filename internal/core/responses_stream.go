package core

// responses_stream.go implements the O2 half of the Responses API surface (freerouter-acf): the
// `response.*` SSE event protocol, driven over the SAME streamMetered loop as chat/legacy
// streaming (routing.go) via the responseEncoder seam. It translates each upstream
// adapter.ChatChunk into the ordered Responses event sequence (docs/design/responses-api.md
// §Streaming, oracle-verified against test/oracle/openrouter/openapi.json's StreamEvents
// discriminator):
//
//	response.created → response.in_progress → response.output_item.added(message) →
//	response.content_part.added → response.output_text.delta(×N) → response.output_text.done →
//	response.content_part.done → response.output_item.done → response.completed
//
// Function-call turns interleave response.output_item.added(function_call) +
// response.function_call_arguments.delta/.done (driven off the streamed tool_calls deltas);
// reasoning turns interleave response.reasoning_text.delta/.done (driven off a delta's
// long-tail `reasoning` field, OpenRouter's incremental reasoning fragment). Every event carries
// a monotonic `sequence_number` — one counter for the WHOLE request, so it does not reset across
// a fallback retry (the counter lives on responsesStreamState, shared via the responsesEncoder's
// `stream` pointer across every attempt on the same reservation).
//
// The COMMIT POINT is unchanged from chat/legacy: streamMetered's chunkHasContent gate (a
// content OR tool-call delta) decides fallback eligibility, independent of what this encoder
// emits — a role-only chunk may still cause response.created/response.in_progress to flush to
// the client on an attempt that later falls back (exactly as a role-only chat.completion.chunk
// already does today), but ensureStarted is idempotent so a retried attempt never re-emits them.

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// responsesStreamState is the mutable, per-REQUEST state threaded through every
// encodeStreamChunk/encodeStreamTerminal/encodeStreamError call for one streamed Responses
// request (routing.go's streamMetered calls the SAME responsesEncoder value — carrying this
// pointer — across every fallback attempt on the shared reservation, so state persists and
// sequence_number stays monotonic across attempts). streamMetered's sink is invoked serially
// (one goroutine reads the upstream stream), so no locking is needed.
type responsesStreamState struct {
	seq     int64
	started bool // response.created/response.in_progress already emitted

	msgOpened bool
	msgDone   bool
	msgItemID string
	msgOutIdx int
	text      strings.Builder

	reasoning *responsesStreamReasoning

	calls     map[int]*responsesStreamCall
	callOrder []int // upstream tool-call index, in first-seen order

	nextOutIdx int
}

// responsesStreamCall tracks one streamed function-call output item, keyed by the upstream
// delta's tool_calls[].index (OpenAI streaming convention: the first partial for an index
// carries id/type/function.name; later partials carry only more function.arguments).
type responsesStreamCall struct {
	itemID string
	callID string
	name   string
	args   strings.Builder
	outIdx int
	opened bool
}

// responsesStreamReasoning tracks the single streamed reasoning output item (if the upstream
// relays reasoning at all).
type responsesStreamReasoning struct {
	itemID string
	outIdx int
	opened bool
	text   strings.Builder
}

func newResponsesStreamState() *responsesStreamState {
	return &responsesStreamState{calls: map[int]*responsesStreamCall{}}
}

func (s *responsesStreamState) nextSeq() int64 {
	n := s.seq
	s.seq++
	return n
}

// ensureStarted emits response.created + response.in_progress exactly once per request, over an
// in-progress snapshot of the response envelope (empty output, zeroed usage — the real output/
// usage are unknown until the stream completes). req (may be nil) is echoed onto the snapshot's
// nine request-config fields, matching the non-stream envelope (freerouter-991).
func (s *responsesStreamState) ensureStarted(id string, created int64, model string, req *ResponsesRequest) []any {
	if s.started {
		return nil
	}
	s.started = true
	snapshot := OpenResponsesResult{
		ID:        "resp_" + id,
		Object:    "response",
		CreatedAt: created,
		Status:    "in_progress",
		Model:     model,
		Output:    []OutputItems{},
		Usage:     ResponsesUsage{},
	}
	snapshot.echoRequestConfig(req)
	return []any{
		respEvtCreated{Type: "response.created", Response: snapshot, SequenceNumber: s.nextSeq()},
		respEvtInProgress{Type: "response.in_progress", Response: snapshot, SequenceNumber: s.nextSeq()},
	}
}

// ensureMessageOpened lazily emits response.output_item.added(message) + response.content_part.added
// the first time ANY assistant text streams — a tool-calls-only turn never opens a message item
// (matching toResponsesResult's non-stream "tool-calls-only emits just the function_call items").
func (s *responsesStreamState) ensureMessageOpened(id string) []any {
	if s.msgOpened {
		return nil
	}
	s.msgOpened = true
	s.msgItemID = "msg_" + id
	s.msgOutIdx = s.nextOutIdx
	s.nextOutIdx++
	item := OutputMessage{
		Type:    "message",
		ID:      s.msgItemID,
		Role:    "assistant",
		Status:  "in_progress",
		Content: []ResponseOutputText{},
	}
	part := ResponseOutputText{Type: "output_text", Text: "", Annotations: []any{}}
	return []any{
		respEvtOutputItemAdded{Type: "response.output_item.added", OutputIndex: s.msgOutIdx, Item: item, SequenceNumber: s.nextSeq()},
		respEvtContentPartAdded{Type: "response.content_part.added", ItemID: s.msgItemID, OutputIndex: s.msgOutIdx, ContentIndex: 0, Part: part, SequenceNumber: s.nextSeq()},
	}
}

// textDelta opens the message item (if not already) and emits one response.output_text.delta,
// accumulating the assembled text for the eventual output_text.done / final result.
func (s *responsesStreamState) textDelta(id, delta string) []any {
	events := s.ensureMessageOpened(id)
	s.text.WriteString(delta)
	events = append(events, respEvtTextDelta{
		Type: "response.output_text.delta", ItemID: s.msgItemID, OutputIndex: s.msgOutIdx,
		ContentIndex: 0, Delta: delta, Logprobs: []any{}, SequenceNumber: s.nextSeq(),
	})
	return events
}

// ensureReasoningOpened lazily emits response.output_item.added(reasoning) the first time a
// reasoning delta streams.
func (s *responsesStreamState) ensureReasoningOpened(id string) *responsesStreamReasoning {
	if s.reasoning != nil {
		return s.reasoning
	}
	s.reasoning = &responsesStreamReasoning{itemID: "reasoning_" + id, outIdx: s.nextOutIdx}
	s.nextOutIdx++
	return s.reasoning
}

// reasoningDelta opens the reasoning item (if not already) and emits response.output_item.added
// (on first call) + one response.reasoning_text.delta.
func (s *responsesStreamState) reasoningDelta(id, delta string) []any {
	r := s.ensureReasoningOpened(id)
	var events []any
	if !r.opened {
		r.opened = true
		item := OutputItemReasoning{Type: "reasoning", ID: r.itemID, Summary: []ReasoningSummaryText{}, Content: []ReasoningTextContent{}}
		events = append(events, respEvtOutputItemAdded{Type: "response.output_item.added", OutputIndex: r.outIdx, Item: item, SequenceNumber: s.nextSeq()})
	}
	r.text.WriteString(delta)
	events = append(events, respEvtReasoningDelta{
		Type: "response.reasoning_text.delta", ItemID: r.itemID, OutputIndex: r.outIdx, ContentIndex: 0,
		Delta: delta, SequenceNumber: s.nextSeq(),
	})
	return events
}

// toolCallDeltaPartial mirrors one entry of a streamed OpenAI tool_calls delta array: the first
// partial for a given index carries id/type/function.name; later partials for the same index
// carry only more function.arguments text.
type toolCallDeltaPartial struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// toolCallDeltas parses a streamed delta's raw tool_calls partials and emits, per call index:
// response.output_item.added(function_call) once (on the first partial for that index), then
// response.function_call_arguments.delta for each non-empty arguments fragment.
func (s *responsesStreamState) toolCallDeltas(id string, raw json.RawMessage) []any {
	var partials []toolCallDeltaPartial
	if json.Unmarshal(raw, &partials) != nil {
		return nil
	}
	var events []any
	for _, p := range partials {
		c := s.calls[p.Index]
		if c == nil {
			c = &responsesStreamCall{}
			s.calls[p.Index] = c
			s.callOrder = append(s.callOrder, p.Index)
		}
		if !c.opened {
			c.opened = true
			c.outIdx = s.nextOutIdx
			s.nextOutIdx++
			callID := p.ID
			if callID == "" {
				callID = "call_" + id + "_" + strconv.Itoa(p.Index)
			}
			c.callID = callID
			c.itemID = callID
			c.name = p.Function.Name
			item := OutputItemFunctionCall{Type: "function_call", ID: c.itemID, CallID: c.callID, Name: c.name, Arguments: "", Status: "in_progress"}
			events = append(events, respEvtOutputItemAdded{Type: "response.output_item.added", OutputIndex: c.outIdx, Item: item, SequenceNumber: s.nextSeq()})
		} else if p.Function.Name != "" && c.name == "" {
			c.name = p.Function.Name
		}
		if p.Function.Arguments != "" {
			c.args.WriteString(p.Function.Arguments)
			events = append(events, respEvtFuncArgsDelta{
				Type: "response.function_call_arguments.delta", ItemID: c.itemID, OutputIndex: c.outIdx,
				Delta: p.Function.Arguments, SequenceNumber: s.nextSeq(),
			})
		}
	}
	return events
}

// reasoningDeltaText extracts an incremental reasoning fragment from a streamed delta's long-tail
// Extra field, if the upstream relayed one. OpenRouter reasoning-capable models stream reasoning
// as a flat `reasoning` string fragment per delta (the streaming analogue of the non-stream
// message's `reasoning`/`reasoning_details`); tolerant of both a bare string and a
// `reasoning_details` array carrying a `text` fragment.
func reasoningDeltaText(d adapter.Delta) string {
	if d.Extra == nil {
		return ""
	}
	if v, ok := d.Extra["reasoning"]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	if v, ok := d.Extra["reasoning_details"]; ok {
		if arr, ok := v.([]any); ok {
			var sb strings.Builder
			for _, e := range arr {
				if obj, ok := e.(map[string]any); ok {
					if s, ok := obj["text"].(string); ok {
						sb.WriteString(s)
					}
				}
			}
			return sb.String()
		}
	}
	return ""
}

// buildFinalResult assembles the complete OpenResponsesResult (output items in output_index
// order) for response.completed / response.failed, from the accumulated stream state — never
// re-deriving it from the raw chunks. usage is the SETTLED MeteredUsage (cost/is_byok relayed
// verbatim via toResponsesUsage, exactly like the non-stream path). req (may be nil) is echoed
// onto the envelope's nine request-config fields, matching the non-stream envelope
// (freerouter-991).
func (s *responsesStreamState) buildFinalResult(id string, created int64, model string, usage *MeteredUsage, meta *FreeRouterMetadata, req *ResponsesRequest) OpenResponsesResult {
	items := make([]OutputItems, s.nextOutIdx)
	filled := make([]bool, s.nextOutIdx)
	if s.reasoning != nil && s.reasoning.opened {
		items[s.reasoning.outIdx] = OutputItemReasoning{
			Type: "reasoning", ID: s.reasoning.itemID, Summary: []ReasoningSummaryText{},
			Content: []ReasoningTextContent{{Type: "reasoning_text", Text: s.reasoning.text.String()}},
		}
		filled[s.reasoning.outIdx] = true
	}
	if s.msgOpened {
		text := s.text.String()
		items[s.msgOutIdx] = OutputMessage{
			Type: "message", ID: s.msgItemID, Role: "assistant", Status: "completed",
			Content: []ResponseOutputText{{Type: "output_text", Text: text, Annotations: []any{}}},
		}
		filled[s.msgOutIdx] = true
	}
	for _, idx := range s.callOrder {
		c := s.calls[idx]
		if c == nil || !c.opened {
			continue
		}
		items[c.outIdx] = OutputItemFunctionCall{
			Type: "function_call", ID: c.itemID, CallID: c.callID, Name: c.name,
			Arguments: c.args.String(), Status: "completed",
		}
		filled[c.outIdx] = true
	}
	var output []OutputItems
	for i, ok := range filled {
		if ok {
			output = append(output, items[i])
		}
	}
	if output == nil {
		output = []OutputItems{}
	}

	var ru ResponsesUsage
	if usage != nil {
		ru = toResponsesUsage(*usage)
	}
	completedAt := created
	res := OpenResponsesResult{
		ID: "resp_" + id, Object: "response", CreatedAt: created, CompletedAt: &completedAt,
		Status: "completed", Model: model, Output: output, Usage: ru, FreeRouterMetadata: meta,
	}
	res.echoRequestConfig(req)
	return res
}

// encodeStreamChunk is the responsesEncoder streaming seam (routing.go's responseEncoder):
// translate one upstream (non-usage) adapter.ChatChunk into the ordered Responses SSE event(s).
func (e responsesEncoder) encodeStreamChunk(id string, created int64, model string, choices []adapter.ChunkChoice) []any {
	st := e.stream
	events := st.ensureStarted(id, created, model, e.req)
	for _, c := range choices {
		if rd := reasoningDeltaText(c.Delta); rd != "" {
			events = append(events, st.reasoningDelta(id, rd)...)
		}
		if c.Delta.Content != "" {
			events = append(events, st.textDelta(id, c.Delta.Content)...)
		}
		if len(c.Delta.ToolCalls) > 0 {
			events = append(events, st.toolCallDeltas(id, c.Delta.ToolCalls)...)
		}
	}
	return events
}

// encodeStreamTerminal closes every output item the stream opened (output_text.done +
// content_part.done + output_item.done for the message; reasoning_text.done + output_item.done
// for reasoning; function_call_arguments.done + output_item.done for each tool call, in
// first-seen order) then emits response.completed carrying the FULL assembled result with the
// SETTLED usage (cost/is_byok relayed verbatim — never recomputed here).
func (e responsesEncoder) encodeStreamTerminal(id string, created int64, model string, usage *MeteredUsage, meta *FreeRouterMetadata) []any {
	st := e.stream
	events := st.ensureStarted(id, created, model, e.req)

	// Never-empty guarantee (matches toResponsesResult's non-stream behavior): a stream that
	// produced no text, no reasoning, and no tool call still emits one empty assistant message.
	if !st.msgOpened && st.reasoning == nil && len(st.callOrder) == 0 {
		events = append(events, st.ensureMessageOpened(id)...)
	}

	if st.msgOpened && !st.msgDone {
		st.msgDone = true
		text := st.text.String()
		part := ResponseOutputText{Type: "output_text", Text: text, Annotations: []any{}}
		item := OutputMessage{
			Type: "message", ID: st.msgItemID, Role: "assistant", Status: "completed",
			Content: []ResponseOutputText{{Type: "output_text", Text: text, Annotations: []any{}}},
		}
		events = append(events,
			respEvtTextDone{Type: "response.output_text.done", ItemID: st.msgItemID, OutputIndex: st.msgOutIdx, ContentIndex: 0, Text: text, Logprobs: []any{}, SequenceNumber: st.nextSeq()},
			respEvtContentPartDone{Type: "response.content_part.done", ItemID: st.msgItemID, OutputIndex: st.msgOutIdx, ContentIndex: 0, Part: part, SequenceNumber: st.nextSeq()},
			respEvtOutputItemDone{Type: "response.output_item.done", OutputIndex: st.msgOutIdx, Item: item, SequenceNumber: st.nextSeq()},
		)
	}
	if st.reasoning != nil && st.reasoning.opened {
		r := st.reasoning
		text := r.text.String()
		item := OutputItemReasoning{Type: "reasoning", ID: r.itemID, Summary: []ReasoningSummaryText{}, Content: []ReasoningTextContent{{Type: "reasoning_text", Text: text}}}
		events = append(events,
			respEvtReasoningDone{Type: "response.reasoning_text.done", ItemID: r.itemID, OutputIndex: r.outIdx, ContentIndex: 0, Text: text, SequenceNumber: st.nextSeq()},
			respEvtOutputItemDone{Type: "response.output_item.done", OutputIndex: r.outIdx, Item: item, SequenceNumber: st.nextSeq()},
		)
	}
	for _, idx := range st.callOrder {
		c := st.calls[idx]
		if c == nil || !c.opened {
			continue
		}
		args := c.args.String()
		item := OutputItemFunctionCall{Type: "function_call", ID: c.itemID, CallID: c.callID, Name: c.name, Arguments: args, Status: "completed"}
		events = append(events,
			respEvtFuncArgsDone{Type: "response.function_call_arguments.done", ItemID: c.itemID, OutputIndex: c.outIdx, Name: c.name, Arguments: args, SequenceNumber: st.nextSeq()},
			respEvtOutputItemDone{Type: "response.output_item.done", OutputIndex: c.outIdx, Item: item, SequenceNumber: st.nextSeq()},
		)
	}

	final := st.buildFinalResult(id, created, model, usage, meta, e.req)
	events = append(events, respEvtCompleted{Type: "response.completed", Response: final, SequenceNumber: st.nextSeq()})
	return events
}

// encodeStreamError conveys a routing failure (exhaustion before any content committed, or a
// post-commit anomaly) as response.failed, carrying whatever partial state the stream had
// assembled and an Error message. ensureStarted is idempotent, so a request that never streamed
// a single chunk (e.g. every candidate errored before its first sink call) still gets a clean
// created→in_progress→failed sequence.
func (e responsesEncoder) encodeStreamError(id string, created int64, model string, msg string) []any {
	st := e.stream
	events := st.ensureStarted(id, created, model, e.req)
	errMsg := msg
	final := OpenResponsesResult{
		ID: "resp_" + id, Object: "response", CreatedAt: created, Status: "failed",
		Model: model, Output: []OutputItems{}, Usage: ResponsesUsage{}, Error: &errMsg,
	}
	final.echoRequestConfig(e.req)
	events = append(events, respEvtFailed{Type: "response.failed", Response: final, SequenceNumber: st.nextSeq()})
	return events
}

// streamResponsesStub emits the canned Responses stream (mirrors streamStub/streamTextStub) when
// the gateway is the unmetered wire-shape stub: no routing, no upstream, no metering — the SAME
// responsesEncoder event machinery, run over the canned reply text.
func streamResponsesStub(w http.ResponseWriter, cfg *Config, model string) {
	sse, err := newSSEWriter(w)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "streaming unsupported by this host")
		return
	}
	id := cfg.newID()
	created := cfg.now().Unix()
	st := newResponsesStreamState()
	enc := responsesEncoder{stream: st}

	emit := func(events []any) {
		for _, ev := range events {
			b, _ := json.Marshal(ev)
			_ = sse.writeData(string(b))
		}
	}
	emit(st.ensureStarted(id, created, model, nil))
	for i, word := range strings.Fields(stubReply) {
		content := word
		if i > 0 {
			content = " " + word
		}
		emit(st.textDelta(id, content))
	}
	emit(enc.encodeStreamTerminal(id, created, model, &MeteredUsage{}, nil))
	_ = sse.writeDone()
}

// --- Responses streaming event envelope types --------------------------------------------------
//
// Field names/shapes mirror the oracle (test/oracle/openrouter/openapi.json) StreamEvents
// discriminator schemas: OpenResponsesCreatedEvent, OpenResponsesInProgressEvent,
// StreamEventsResponseOutputItemAdded/Done, ContentPartAddedEvent/ContentPartDoneEvent,
// TextDeltaEvent/TextDoneEvent, FunctionCallArgsDeltaEvent/DoneEvent, ReasoningDeltaEvent/
// DoneEvent, StreamEventsResponseCompleted, StreamEventsResponseFailed.

type respEvtCreated struct {
	Type           string              `json:"type"` // "response.created"
	Response       OpenResponsesResult `json:"response"`
	SequenceNumber int64               `json:"sequence_number"`
}

type respEvtInProgress struct {
	Type           string              `json:"type"` // "response.in_progress"
	Response       OpenResponsesResult `json:"response"`
	SequenceNumber int64               `json:"sequence_number"`
}

type respEvtCompleted struct {
	Type           string              `json:"type"` // "response.completed"
	Response       OpenResponsesResult `json:"response"`
	SequenceNumber int64               `json:"sequence_number"`
}

type respEvtFailed struct {
	Type           string              `json:"type"` // "response.failed"
	Response       OpenResponsesResult `json:"response"`
	SequenceNumber int64               `json:"sequence_number"`
}

type respEvtOutputItemAdded struct {
	Type           string      `json:"type"` // "response.output_item.added"
	OutputIndex    int         `json:"output_index"`
	Item           OutputItems `json:"item"`
	SequenceNumber int64       `json:"sequence_number"`
}

type respEvtOutputItemDone struct {
	Type           string      `json:"type"` // "response.output_item.done"
	OutputIndex    int         `json:"output_index"`
	Item           OutputItems `json:"item"`
	SequenceNumber int64       `json:"sequence_number"`
}

type respEvtContentPartAdded struct {
	Type           string `json:"type"` // "response.content_part.added"
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	ContentIndex   int    `json:"content_index"`
	Part           any    `json:"part"`
	SequenceNumber int64  `json:"sequence_number"`
}

type respEvtContentPartDone struct {
	Type           string `json:"type"` // "response.content_part.done"
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	ContentIndex   int    `json:"content_index"`
	Part           any    `json:"part"`
	SequenceNumber int64  `json:"sequence_number"`
}

type respEvtTextDelta struct {
	Type           string `json:"type"` // "response.output_text.delta"
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	ContentIndex   int    `json:"content_index"`
	Delta          string `json:"delta"`
	Logprobs       []any  `json:"logprobs"`
	SequenceNumber int64  `json:"sequence_number"`
}

type respEvtTextDone struct {
	Type           string `json:"type"` // "response.output_text.done"
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	ContentIndex   int    `json:"content_index"`
	Text           string `json:"text"`
	Logprobs       []any  `json:"logprobs"`
	SequenceNumber int64  `json:"sequence_number"`
}

type respEvtFuncArgsDelta struct {
	Type           string `json:"type"` // "response.function_call_arguments.delta"
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	Delta          string `json:"delta"`
	SequenceNumber int64  `json:"sequence_number"`
}

type respEvtFuncArgsDone struct {
	Type           string `json:"type"` // "response.function_call_arguments.done"
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	Name           string `json:"name"`
	Arguments      string `json:"arguments"`
	SequenceNumber int64  `json:"sequence_number"`
}

type respEvtReasoningDelta struct {
	Type           string `json:"type"` // "response.reasoning_text.delta"
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	ContentIndex   int    `json:"content_index"`
	Delta          string `json:"delta"`
	SequenceNumber int64  `json:"sequence_number"`
}

type respEvtReasoningDone struct {
	Type           string `json:"type"` // "response.reasoning_text.done"
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	ContentIndex   int    `json:"content_index"`
	Text           string `json:"text"`
	SequenceNumber int64  `json:"sequence_number"`
}
