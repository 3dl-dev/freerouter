package core

// responses.go is freerouter's OpenAI/OpenRouter RESPONSES API surface (POST /responses). Unlike
// OpenAI's own Responses API, OpenRouter's is STATELESS (oracle: `store` const false,
// `previous_response_id` unsupported, no retrieve/store/delete endpoints) — so freerouter implements
// it as a pure STATELESS TRANSLATE-TO-CHAT layer, exactly like the legacy /completions surface
// (text_completions.go):
//
//   ResponsesRequest ──ingress translate──▶ ChatCompletionRequest ──routeMetered──▶ served chat
//   result ──egress reshape (toResponsesResult)──▶ OpenResponsesResult (object:"response").
//
// It reuses routeMetered VERBATIM through the encoder seam (responsesEncoder, below): reserve →
// credential → egress → settle → fallback is byte-identical to chat, so the Responses path is
// un-bypassably metered and the six metering-correctness invariants (fallback_test.go) hold by
// construction. freerouter computes no cost — usage.cost/is_byok are the meter's settled numbers,
// relayed verbatim.
//
// SCOPE (O1 — freerouter-650): non-stream translation + the core output items (message /
// function_call / reasoning). Streaming Responses SSE (the response.* event protocol) is O2 — a
// stream request is rejected pre-reservation here; the responsesEncoder stream methods are a
// documented O2 seam. Server-side tools (web_search / file_search / code_interpreter / apply_patch)
// and any stateful store are DEFERRED/reserved.
//
// Wire shapes mirror the oracle (test/oracle/openrouter/openapi.json): ResponsesRequest, Inputs,
// OpenResponsesResult/BaseResponsesResult, OutputMessage/ResponseOutputText, OutputItemFunctionCall,
// OutputItemReasoning, Usage/OpenAIResponsesUsage, TextExtendedConfig/Formats.

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// ResponsesRequest mirrors the oracle ResponsesRequest (the stateless subset freerouter supports).
// `input` is raw JSON so it carries EITHER a string OR an item array unchanged (oracle Inputs).
// The OpenAI sampling controls + OpenRouter routing directives are typed and threaded into the chat
// request; `tools`/`tool_choice`/`text` are raw JSON reshaped at ingress; everything else a drop-in
// client sends is captured verbatim in Extra so nothing is dropped. `store` / `previous_response_id`
// / `background` are typed only so the stateless REJECT gate can inspect them pre-reservation.
type ResponsesRequest struct {
	Model            string          `json:"model"`
	Input            json.RawMessage `json:"input"`
	Instructions     *string         `json:"instructions,omitempty"`
	Stream           bool            `json:"stream,omitempty"`
	MaxOutputTokens  *int            `json:"max_output_tokens,omitempty"`
	Temperature       *float64        `json:"temperature,omitempty"`
	TopP              *float64        `json:"top_p,omitempty"`
	FrequencyPenalty  *float64        `json:"frequency_penalty,omitempty"`
	PresencePenalty   *float64        `json:"presence_penalty,omitempty"`
	Metadata          json.RawMessage `json:"metadata,omitempty"`            // echoed back verbatim; not threaded to chat
	ParallelToolCalls *bool           `json:"parallel_tool_calls,omitempty"` // echoed back verbatim; not threaded to chat

	// Structured request fields — reshaped at ingress onto the chat request (raw JSON, mirrored).
	Tools      json.RawMessage `json:"tools,omitempty"`       // flat function tools → nested chat tools
	ToolChoice json.RawMessage `json:"tool_choice,omitempty"` // Responses tool_choice → chat tool_choice
	Text       json.RawMessage `json:"text,omitempty"`        // TextExtendedConfig {format, verbosity}

	// OpenRouter routing directives — threaded 1:1 into the chat request.
	Reasoning json.RawMessage `json:"reasoning,omitempty"`
	Provider  json.RawMessage `json:"provider,omitempty"`
	Models    []string        `json:"models,omitempty"`

	// Stateful fields freerouter REJECTS pre-reservation (OpenRouter's stateless 400s). Typed only
	// so the gate can inspect them; never threaded downstream.
	Store              *bool           `json:"store,omitempty"`
	PreviousResponseID json.RawMessage `json:"previous_response_id,omitempty"`
	Background         *bool           `json:"background,omitempty"`

	Extra map[string]any `json:"-"`
}

// UnmarshalJSON decodes the typed fields AND captures every other top-level key into Extra (like
// ChatCompletionRequest), so nothing a drop-in Responses client sends is silently dropped.
func (r *ResponsesRequest) UnmarshalJSON(data []byte) error {
	type alias ResponsesRequest
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*r = ResponsesRequest(a)

	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	known := responsesRequestKnownKeys()
	extra := make(map[string]any)
	for k, v := range all {
		if _, isKnown := known[k]; isKnown {
			continue
		}
		var val any
		if err := json.Unmarshal(v, &val); err != nil {
			return err
		}
		extra[k] = val
	}
	if len(extra) > 0 {
		r.Extra = extra
	}
	return nil
}

var (
	respReqKeysOnce sync.Once
	respReqKeys     map[string]struct{}
)

func responsesRequestKnownKeys() map[string]struct{} {
	respReqKeysOnce.Do(func() {
		respReqKeys = map[string]struct{}{}
		rt := reflect.TypeOf(ResponsesRequest{})
		for i := 0; i < rt.NumField(); i++ {
			name := strings.Split(rt.Field(i).Tag.Get("json"), ",")[0]
			if name == "" || name == "-" {
				continue
			}
			respReqKeys[name] = struct{}{}
		}
	})
	return respReqKeys
}

// OutputItems is one entry of OpenResponsesResult.output — a discriminated union keyed by `type`
// (message / function_call / reasoning / … ). Modeled as `any` so each concrete item marshals its
// own oracle shape; O1 emits OutputMessage, OutputItemFunctionCall, and OutputItemReasoning.
type OutputItems = any

// OpenResponsesResult mirrors the oracle OpenResponsesResult (allOf BaseResponsesResult): the
// complete non-streaming Responses envelope. `object` is always "response"; `status` "completed" on
// a served result. `error`/`incomplete_details` are present-but-null on success (oracle-nullable).
type OpenResponsesResult struct {
	ID                 string              `json:"id"`
	Object             string              `json:"object"` // "response"
	CreatedAt          int64               `json:"created_at"`
	CompletedAt        *int64              `json:"completed_at"`
	Status             string              `json:"status"` // "completed"
	Model              string              `json:"model"`
	Output             []OutputItems       `json:"output"`
	Usage              ResponsesUsage      `json:"usage"`
	Error              *string             `json:"error"`              // present-but-null on success
	IncompleteDetails  *string             `json:"incomplete_details"` // present-but-null on success
	FreeRouterMetadata *FreeRouterMetadata `json:"freerouter_metadata,omitempty"`

	// Request-config ECHO fields (freerouter-991): the oracle requires all nine present on every
	// OpenResponsesResult (BaseResponsesResult.required). These are pure echoes of what the
	// REQUEST carried — never fabricated, never touching the settled usage/cost path — populated
	// by echoRequestConfig from the originating ResponsesRequest. Nullable-per-oracle fields
	// (Temperature/TopP/PresencePenalty/FrequencyPenalty/Instructions/Metadata) marshal to `null`
	// when the request left them unset (no omitempty — the oracle requires the KEY present);
	// non-nullable ones (ParallelToolCalls/Tools/ToolChoice) default per the oracle's own example
	// (true / [] / "auto") when unset.
	Temperature       *float64        `json:"temperature"`
	TopP              *float64        `json:"top_p"`
	PresencePenalty   *float64        `json:"presence_penalty"`
	FrequencyPenalty  *float64        `json:"frequency_penalty"`
	Instructions      *string         `json:"instructions"`
	Metadata          json.RawMessage `json:"metadata"`
	ParallelToolCalls bool            `json:"parallel_tool_calls"`
	Tools             json.RawMessage `json:"tools"`
	ToolChoice        json.RawMessage `json:"tool_choice"`
}

// echoRequestConfig stamps the nine oracle-required request-config echo fields onto the response
// envelope from the originating ResponsesRequest. Pure echo: never recomputed, never inventing a
// value the request didn't carry. r may be nil (the unmetered stub paths carry no originating
// request) — the oracle's own defaults apply in that case (matches BaseResponsesResult's own
// example: parallel_tool_calls:true, tool_choice:"auto", tools:[]).
func (res *OpenResponsesResult) echoRequestConfig(r *ResponsesRequest) {
	res.Metadata = json.RawMessage("null")
	res.Tools = json.RawMessage("[]")
	res.ToolChoice = json.RawMessage(`"auto"`)
	res.ParallelToolCalls = true
	if r == nil {
		return
	}
	res.Temperature = r.Temperature
	res.TopP = r.TopP
	res.PresencePenalty = r.PresencePenalty
	res.FrequencyPenalty = r.FrequencyPenalty
	res.Instructions = r.Instructions
	if len(r.Metadata) > 0 && string(r.Metadata) != "null" {
		res.Metadata = r.Metadata
	}
	if r.ParallelToolCalls != nil {
		res.ParallelToolCalls = *r.ParallelToolCalls
	}
	if len(r.Tools) > 0 {
		res.Tools = r.Tools
	}
	if len(r.ToolChoice) > 0 {
		res.ToolChoice = r.ToolChoice
	}
}

// OutputMessage mirrors the oracle OutputMessage: an assistant message whose content is an array of
// output_text parts. `annotations` is always present (empty when the model cited nothing).
type OutputMessage struct {
	Type    string               `json:"type"` // "message"
	ID      string               `json:"id"`
	Role    string               `json:"role"`   // "assistant"
	Status  string               `json:"status"` // "completed"
	Content []ResponseOutputText `json:"content"`
}

// ResponseOutputText mirrors the oracle ResponseOutputText content item.
type ResponseOutputText struct {
	Type        string `json:"type"` // "output_text"
	Text        string `json:"text"`
	Annotations []any  `json:"annotations"`
}

// OutputItemFunctionCall mirrors the oracle OutputItemFunctionCall: a model-initiated function call.
type OutputItemFunctionCall struct {
	Type      string `json:"type"` // "function_call"
	ID        string `json:"id"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Status    string `json:"status,omitempty"`
}

// OutputItemReasoning mirrors the oracle OutputItemReasoning: a reasoning output item. `summary` is
// oracle-required (an array, possibly empty). `content` (reasoning_text items) is emitted when the
// upstream relayed reasoning text.
type OutputItemReasoning struct {
	Type    string                 `json:"type"` // "reasoning"
	ID      string                 `json:"id"`
	Summary []ReasoningSummaryText `json:"summary"`
	Content []ReasoningTextContent `json:"content,omitempty"`
}

// ReasoningSummaryText mirrors the oracle ReasoningSummaryText (summary[] item).
type ReasoningSummaryText struct {
	Type string `json:"type"` // "summary_text"
	Text string `json:"text"`
}

// ReasoningTextContent mirrors the oracle ReasoningTextContent (content[] item).
type ReasoningTextContent struct {
	Type string `json:"type"` // "reasoning_text"
	Text string `json:"text"`
}

// ResponsesUsage mirrors the oracle Usage (OpenAIResponsesUsage + the MOAT cost/is_byok). All
// counts come from the SETTLED numbers (relayed via MeteredUsage) — input_tokens=prompt_tokens,
// output_tokens=completion_tokens, cached_tokens from the cache split; cost/is_byok are the meter's
// authoritative settled values, NEVER recomputed here.
type ResponsesUsage struct {
	InputTokens         int                         `json:"input_tokens"`
	InputTokensDetails  ResponsesInputTokenDetails  `json:"input_tokens_details"`
	OutputTokens        int                         `json:"output_tokens"`
	OutputTokensDetails ResponsesOutputTokenDetails `json:"output_tokens_details"`
	TotalTokens         int                         `json:"total_tokens"`
	Cost                float64                     `json:"cost"`
	IsBYOK              bool                        `json:"is_byok"`
}

// ResponsesInputTokenDetails mirrors OpenAIResponsesUsage.input_tokens_details (cached_tokens
// required; cache_write_tokens present only when the endpoint reported cache writes).
type ResponsesInputTokenDetails struct {
	CachedTokens     int  `json:"cached_tokens"`
	CacheWriteTokens *int `json:"cache_write_tokens,omitempty"`
}

// ResponsesOutputTokenDetails mirrors OpenAIResponsesUsage.output_tokens_details.
type ResponsesOutputTokenDetails struct {
	ReasoningTokens int `json:"reasoning_tokens"`
}

// responsesEncoder renders the Responses `response` envelope through the shared metered path
// (routing.go's responseEncoder seam). Non-stream (O1) reshapes the buffered choices directly.
// Streaming (O2, responses_stream.go) drives the response.* SSE event protocol — response.created,
// response.output_item.*, response.completed, … — NOT chat.completion.chunk fragments. `stream`
// carries the per-REQUEST mutable state (sequence_number, open item/content-part tracking) shared
// across every encodeStreamChunk/encodeStreamTerminal/encodeStreamError call for one streamed
// request (including across fallback attempts on the SAME reservation — see responses_stream.go).
// It is unused on the non-stream path.
type responsesEncoder struct {
	stream *responsesStreamState
	req    *ResponsesRequest // originating request, for the config-echo fields (freerouter-991)
}

func (e responsesEncoder) encodeNonStream(cfg *Config, egress meteredEgress, model string, choices []adapter.Choice, usage MeteredUsage, meta *FreeRouterMetadata) any {
	return toResponsesResult(completionID(cfg, egress), cfg.now().Unix(), model, choices, usage, meta, e.req)
}

// handleResponses serves POST /responses. It rejects the stateless-incompatible fields pre-
// reservation (no metering), translates the Responses request into a chat request, and drives it
// through the SAME metered path as chat (routeMetered with the responsesEncoder), reshaping the
// served chat result into the `response` envelope. When the gateway is the unmetered wire-shape
// stub, it returns a canned `response` (mirroring the chat/text stubs).
func handleResponses(w http.ResponseWriter, r *http.Request, cfg *Config) {
	var req ResponsesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}
	if len(req.Input) == 0 || string(req.Input) == "null" {
		writeAPIError(w, http.StatusBadRequest, "input is required")
		return
	}

	// STATELESS REJECT gate (OpenRouter's documented 400s). These run BEFORE any Reserve — a
	// rejected request is never metered.
	if req.Store != nil && *req.Store {
		writeAPIError(w, http.StatusBadRequest, "store must be false: the Responses API is stateless")
		return
	}
	if len(req.PreviousResponseID) > 0 && string(req.PreviousResponseID) != "null" {
		writeAPIError(w, http.StatusBadRequest, "previous_response_id is not supported: the Responses API is stateless")
		return
	}
	if req.Background != nil && *req.Background {
		writeAPIError(w, http.StatusBadRequest, "background mode is not supported")
		return
	}

	chatReq, err := req.toChatRequest()
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}

	if cfg.metered() {
		// O2 (freerouter-acf): stream:true drives the SAME metered path — routeMetered dispatches
		// to streamMetered off chatReq.Stream, and the responsesEncoder renders the response.*
		// SSE event protocol per streamed chunk (responses_stream.go). Fresh mutable stream state
		// per request; unused on the non-stream path.
		routeMetered(w, r, cfg, chatReq, responsesEncoder{stream: newResponsesStreamState(), req: &req})
		return
	}

	// Unmetered wire-shape stub (mirrors the chat/text stubs): no routing, no upstream, no metering.
	model := req.Model
	if model == "" {
		model = "freerouter/skeleton"
	}
	if req.Stream {
		streamResponsesStub(w, cfg, model)
		return
	}
	writeJSON(w, http.StatusOK, stubResponsesResult(cfg.newID(), cfg.now().Unix(), model))
}

// toChatRequest translates the Responses request into an internal chat request, reusing the whole
// chat metered/routing/fallback/settle machinery. Sampling + routing directives thread 1:1;
// input/tools/tool_choice/text are reshaped onto their chat equivalents so existing validation
// (multimodal.go, structured.go) applies unchanged; instructions prepend as a system message.
func (r ResponsesRequest) toChatRequest() (ChatCompletionRequest, error) {
	msgs, err := responsesInputToMessages(r.Input)
	if err != nil {
		return ChatCompletionRequest{}, err
	}
	if r.Instructions != nil && *r.Instructions != "" {
		msgs = append([]ChatMessage{{Role: "system", Content: TextContent(*r.Instructions)}}, msgs...)
	}

	chat := ChatCompletionRequest{
		Model:            r.Model,
		Messages:         msgs,
		Stream:           r.Stream,
		MaxTokens:        r.MaxOutputTokens,
		Temperature:      r.Temperature,
		TopP:             r.TopP,
		FrequencyPenalty: r.FrequencyPenalty,
		PresencePenalty:  r.PresencePenalty,
		Reasoning:        r.Reasoning,
		Provider:         r.Provider,
		Models:           r.Models,
		Extra:            r.Extra,
	}
	if len(r.Tools) > 0 {
		chat.Tools = responsesToolsToChat(r.Tools)
	}
	if len(r.ToolChoice) > 0 {
		chat.ToolChoice = responsesToolChoiceToChat(r.ToolChoice)
	}
	if rf := responsesTextToResponseFormat(r.Text); len(rf) > 0 {
		chat.ResponseFormat = rf
	}
	return chat, nil
}

// responsesInputToMessages reshapes the Responses `input` (a string OR an item array) into chat
// messages. A bare string is a single user message. An item array maps each item:
//   - message (EasyInputMessage / InputMessageItem / OutputMessageItem): → chat message, content
//     reshaped from Responses input parts (input_text/input_image) to chat parts (text/image_url);
//     role "developer" folds to "system".
//   - function_call: → assistant message with a chat tool_calls turn.
//   - function_call_output: → tool message (content = output, tool_call_id = call_id).
//   - reasoning: skipped (model-internal prior-turn reasoning; chat has no slot for it).
//
// A structurally-unusable input is a client error (surfaced as a 400 pre-reservation).
func responsesInputToMessages(raw json.RawMessage) ([]ChatMessage, error) {
	// Bare string input → single user message.
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []ChatMessage{{Role: "user", Content: TextContent(s)}}, nil
	}

	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, errBadInput
	}

	var msgs []ChatMessage
	for _, it := range items {
		var head struct {
			Type string `json:"type"`
			Role string `json:"role"`
		}
		if err := json.Unmarshal(it, &head); err != nil {
			return nil, errBadInput
		}
		// EasyInputMessage may omit `type` — a `role` marks it a message.
		kind := head.Type
		if kind == "" && head.Role != "" {
			kind = "message"
		}
		switch kind {
		case "message":
			m, err := responsesMessageItemToChat(it)
			if err != nil {
				return nil, err
			}
			msgs = append(msgs, m)
		case "function_call":
			m, err := responsesFunctionCallItemToChat(it)
			if err != nil {
				return nil, err
			}
			msgs = append(msgs, m)
		case "function_call_output":
			m, err := responsesFunctionCallOutputItemToChat(it)
			if err != nil {
				return nil, err
			}
			msgs = append(msgs, m)
		case "reasoning":
			// Prior-turn reasoning item — no chat equivalent; skip.
			continue
		default:
			// Unknown/forward-compat item type — skip rather than fail (server tools are deferred).
			continue
		}
	}
	if len(msgs) == 0 {
		return nil, errBadInput
	}
	return msgs, nil
}

var errBadInput = &apiInputError{"input must be a string or an array of input items"}

// apiInputError carries a client-facing 400 message for a malformed Responses input.
type apiInputError struct{ msg string }

func (e *apiInputError) Error() string { return e.msg }

// responsesMessageItemToChat reshapes a Responses message item into a chat message. Content is
// reshaped from Responses input parts to chat content parts; role "developer" folds to "system".
func responsesMessageItemToChat(raw json.RawMessage) (ChatMessage, error) {
	var mi struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &mi); err != nil {
		return ChatMessage{}, errBadInput
	}
	role := mi.Role
	if role == "developer" {
		role = "system"
	}
	return ChatMessage{Role: role, Content: responsesContentToChat(mi.Content)}, nil
}

// responsesContentToChat reshapes a Responses message content value (string OR input-part array)
// into a chat content value. A string passes through as the chat content scalar. An array's parts
// are reshaped: input_text{text} → {type:"text",text}; input_image{image_url,detail} →
// {type:"image_url",image_url:{url,detail}} (so multimodal.go validation applies); other/unknown
// parts pass through verbatim. A non-string, non-array content is returned unchanged.
func responsesContentToChat(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return TextContent("")
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return TextContent(s)
	}
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		return raw // not an array — leave as-is (upstream/adapter decides)
	}
	out := make([]json.RawMessage, 0, len(parts))
	for _, p := range parts {
		out = append(out, responsesPartToChat(p))
	}
	b, err := json.Marshal(out)
	if err != nil {
		return raw
	}
	return b
}

// responsesPartToChat reshapes one Responses input content part into a chat content part.
func responsesPartToChat(raw json.RawMessage) json.RawMessage {
	var head struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &head) != nil {
		return raw
	}
	switch head.Type {
	case "input_text":
		var p struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(raw, &p)
		b, err := json.Marshal(map[string]any{"type": "text", "text": p.Text})
		if err != nil {
			return raw
		}
		return b
	case "input_image":
		// Responses input_image carries image_url as a STRING (+ optional detail); chat wants an
		// image_url OBJECT {url, detail}.
		var p struct {
			ImageURL string `json:"image_url"`
			Detail   string `json:"detail,omitempty"`
		}
		_ = json.Unmarshal(raw, &p)
		img := map[string]any{"url": p.ImageURL}
		if p.Detail != "" {
			img["detail"] = p.Detail
		}
		b, err := json.Marshal(map[string]any{"type": "image_url", "image_url": img})
		if err != nil {
			return raw
		}
		return b
	default:
		// input_file / input_audio / input_video / unknown — pass through; the adapter/upstream
		// decides support. freerouter drops no content part.
		return raw
	}
}

// responsesFunctionCallItemToChat reshapes a Responses function_call input item into a chat
// assistant message carrying a tool_calls turn.
func responsesFunctionCallItemToChat(raw json.RawMessage) (ChatMessage, error) {
	var fc struct {
		CallID    string `json:"call_id"`
		ID        string `json:"id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	if err := json.Unmarshal(raw, &fc); err != nil {
		return ChatMessage{}, errBadInput
	}
	id := fc.CallID
	if id == "" {
		id = fc.ID
	}
	toolCalls := []map[string]any{{
		"id":       id,
		"type":     "function",
		"function": map[string]any{"name": fc.Name, "arguments": fc.Arguments},
	}}
	b, err := json.Marshal(toolCalls)
	if err != nil {
		return ChatMessage{}, errBadInput
	}
	return ChatMessage{Role: "assistant", ToolCalls: b}, nil
}

// responsesFunctionCallOutputItemToChat reshapes a Responses function_call_output input item into a
// chat tool-result message.
func responsesFunctionCallOutputItemToChat(raw json.RawMessage) (ChatMessage, error) {
	var fo struct {
		CallID string          `json:"call_id"`
		Output json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(raw, &fo); err != nil {
		return ChatMessage{}, errBadInput
	}
	// output is a string OR an array of content parts; a string is the common case (tool result).
	var content json.RawMessage
	var s string
	if json.Unmarshal(fo.Output, &s) == nil {
		content = TextContent(s)
	} else {
		content = responsesContentToChat(fo.Output)
	}
	return ChatMessage{Role: "tool", ToolCallID: fo.CallID, Content: content}, nil
}

// responsesToolsToChat reshapes the Responses FLAT function tools ({type:"function", name,
// description, parameters, strict}) into the NESTED chat tool shape ({type:"function",
// function:{name, description, parameters, strict}}). A non-function tool (server tool — deferred)
// passes through verbatim so nothing is silently dropped; the adapter/upstream decides support.
func responsesToolsToChat(raw json.RawMessage) json.RawMessage {
	var tools []json.RawMessage
	if json.Unmarshal(raw, &tools) != nil {
		return raw
	}
	out := make([]json.RawMessage, 0, len(tools))
	for _, t := range tools {
		var head struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(t, &head) != nil || head.Type != "function" {
			out = append(out, t) // non-function / unknown tool → verbatim
			continue
		}
		var ft struct {
			Name        string          `json:"name"`
			Description string          `json:"description,omitempty"`
			Parameters  json.RawMessage `json:"parameters,omitempty"`
			Strict      *bool           `json:"strict,omitempty"`
		}
		if json.Unmarshal(t, &ft) != nil {
			out = append(out, t)
			continue
		}
		fn := map[string]any{"name": ft.Name}
		if ft.Description != "" {
			fn["description"] = ft.Description
		}
		if len(ft.Parameters) > 0 {
			fn["parameters"] = ft.Parameters
		}
		if ft.Strict != nil {
			fn["strict"] = *ft.Strict
		}
		b, err := json.Marshal(map[string]any{"type": "function", "function": fn})
		if err != nil {
			out = append(out, t)
			continue
		}
		out = append(out, b)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return raw
	}
	return b
}

// responsesToolChoiceToChat reshapes the Responses tool_choice onto the chat tool_choice. The string
// forms ("auto"/"none"/"required") are identical and pass through. The object function form
// {type:"function", name} becomes the chat {type:"function", function:{name}}. Other object forms
// (server-tool choices — deferred) pass through verbatim.
func responsesToolChoiceToChat(raw json.RawMessage) json.RawMessage {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return raw // "auto" / "none" / "required" — identical in chat
	}
	var obj struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		return raw
	}
	if obj.Type == "function" && obj.Name != "" {
		b, err := json.Marshal(map[string]any{"type": "function", "function": map[string]any{"name": obj.Name}})
		if err != nil {
			return raw
		}
		return b
	}
	return raw
}

// responsesTextToResponseFormat reshapes the Responses `text.format` (a FLAT FormatJsonSchemaConfig
// {type:"json_schema", name, schema, strict, description}) into the chat NESTED response_format
// ({type:"json_schema", json_schema:{name, schema, strict, description}}), so structured.go's
// existing json_schema validation applies unchanged. A text/json_object format passes through as its
// bare {type} object. Returns nil when there is no format to apply.
func responsesTextToResponseFormat(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var tc struct {
		Format json.RawMessage `json:"format"`
	}
	if json.Unmarshal(raw, &tc) != nil || len(tc.Format) == 0 {
		return nil
	}
	var f struct {
		Type        string          `json:"type"`
		Name        string          `json:"name"`
		Schema      json.RawMessage `json:"schema"`
		Strict      *bool           `json:"strict"`
		Description string          `json:"description,omitempty"`
	}
	if json.Unmarshal(tc.Format, &f) != nil {
		return nil
	}
	if f.Type != "json_schema" {
		// text / json_object — forward the bare {type} object (structured.go handles it verbatim).
		return tc.Format
	}
	js := map[string]any{"name": f.Name, "schema": f.Schema}
	if f.Strict != nil {
		js["strict"] = *f.Strict
	}
	if f.Description != "" {
		js["description"] = f.Description
	}
	b, err := json.Marshal(map[string]any{"type": "json_schema", "json_schema": js})
	if err != nil {
		return nil
	}
	return b
}

// toResponsesResult reshapes the served chat choices into the Responses `response` envelope. Per
// choice it emits, in order: reasoning items (from the message's reasoning_details), an OutputMessage
// carrying the assistant text (output_text), and OutputItemFunctionCall items (from the message's
// tool_calls). Usage is built from the SETTLED numbers (relayed via MeteredUsage): input=prompt,
// output=completion, cache split, cost/is_byok verbatim — never recomputed. id="resp_"+generationID.
// req is the originating ResponsesRequest (may be nil), echoed onto the envelope's nine
// request-config fields via echoRequestConfig (freerouter-991) — pure echo, unrelated to usage.
func toResponsesResult(generationID string, created int64, model string, choices []adapter.Choice, usage MeteredUsage, meta *FreeRouterMetadata, req *ResponsesRequest) OpenResponsesResult {
	var output []OutputItems
	for i, c := range choices {
		itemID := generationID
		if len(choices) > 1 {
			itemID = generationID + "-" + strconv.Itoa(i)
		}
		// Reasoning first (matches the OpenAI Responses output ordering).
		output = append(output, reasoningItems(c.Message, "reasoning_"+itemID)...)

		text := messageContentText(c.Message.Content)
		calls := functionCallItems(c.Message.ToolCalls, itemID)
		// Emit an assistant message when there is text, or when there is nothing else to emit (so
		// the output is never empty). A tool-calls-only turn emits just the function_call items.
		if text != "" || len(calls) == 0 {
			output = append(output, OutputMessage{
				Type:    "message",
				ID:      "msg_" + itemID,
				Role:    "assistant",
				Status:  "completed",
				Content: []ResponseOutputText{{Type: "output_text", Text: text, Annotations: []any{}}},
			})
		}
		output = append(output, calls...)
	}

	completedAt := created
	res := OpenResponsesResult{
		ID:                 "resp_" + generationID,
		Object:             "response",
		CreatedAt:          created,
		CompletedAt:        &completedAt,
		Status:             "completed",
		Model:              model,
		Output:             output,
		Usage:              toResponsesUsage(usage),
		FreeRouterMetadata: meta,
	}
	res.echoRequestConfig(req)
	return res
}

// toResponsesUsage maps the settled MeteredUsage onto the Responses usage shape. Counts come from
// the meter's settled numbers; cost/is_byok are relayed verbatim (never recomputed).
func toResponsesUsage(u MeteredUsage) ResponsesUsage {
	ru := ResponsesUsage{
		InputTokens:  u.PromptTokens,
		OutputTokens: u.CompletionTokens,
		TotalTokens:  u.TotalTokens,
		Cost:         u.Cost,
		IsBYOK:       u.IsBYOK,
	}
	if u.PromptTokensDetails != nil {
		ru.InputTokensDetails.CachedTokens = u.PromptTokensDetails.CachedTokens
		if u.PromptTokensDetails.CacheWriteTokens > 0 {
			cw := u.PromptTokensDetails.CacheWriteTokens
			ru.InputTokensDetails.CacheWriteTokens = &cw
		}
	}
	return ru
}

// functionCallItems reshapes a served assistant message's chat tool_calls (raw JSON array of
// {id, type:"function", function:{name, arguments}}) into Responses OutputItemFunctionCall items.
// A tool_call with no id gets a synthesized one derived from the completion id + its index.
func functionCallItems(rawToolCalls json.RawMessage, baseID string) []OutputItems {
	if len(rawToolCalls) == 0 {
		return nil
	}
	var calls []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if json.Unmarshal(rawToolCalls, &calls) != nil {
		return nil
	}
	out := make([]OutputItems, 0, len(calls))
	for i, tc := range calls {
		id := tc.ID
		if id == "" {
			id = "call_" + baseID + "_" + strconv.Itoa(i)
		}
		out = append(out, OutputItemFunctionCall{
			Type:      "function_call",
			ID:        id,
			CallID:    id,
			Name:      tc.Function.Name,
			Arguments: tc.Function.Arguments,
			Status:    "completed",
		})
	}
	return out
}

// reasoningItems extracts an OutputItemReasoning from a served message's `reasoning_details` (an
// OpenRouter long-tail message field, captured in Extra) when present. It is tolerant: a
// reasoning_details array of {text|summary, type} objects becomes summary_text/reasoning_text
// entries; a bare `reasoning` string also yields one item. Returns nil when the message carries no
// reasoning, so a non-reasoning completion's output is unchanged.
func reasoningItems(m adapter.Message, id string) []OutputItems {
	if m.Extra == nil {
		return nil
	}
	raw, ok := m.Extra["reasoning_details"]
	if ok {
		details := reasoningDetailsToItem(raw, id)
		if details != nil {
			return []OutputItems{details}
		}
	}
	if rv, ok := m.Extra["reasoning"]; ok {
		if s, ok := rv.(string); ok && s != "" {
			return []OutputItems{OutputItemReasoning{
				Type:    "reasoning",
				ID:      id,
				Summary: []ReasoningSummaryText{},
				Content: []ReasoningTextContent{{Type: "reasoning_text", Text: s}},
			}}
		}
	}
	return nil
}

// reasoningDetailsToItem builds an OutputItemReasoning from a decoded reasoning_details value (an
// array of objects each carrying some text under `text` or `summary`). Returns nil if nothing usable
// is found.
func reasoningDetailsToItem(v any, id string) *OutputItemReasoning {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	item := &OutputItemReasoning{Type: "reasoning", ID: id, Summary: []ReasoningSummaryText{}}
	for _, e := range arr {
		obj, ok := e.(map[string]any)
		if !ok {
			continue
		}
		if s, ok := obj["summary"].(string); ok && s != "" {
			item.Summary = append(item.Summary, ReasoningSummaryText{Type: "summary_text", Text: s})
		}
		if s, ok := obj["text"].(string); ok && s != "" {
			item.Content = append(item.Content, ReasoningTextContent{Type: "reasoning_text", Text: s})
		}
	}
	if len(item.Summary) == 0 && len(item.Content) == 0 {
		return nil
	}
	return item
}

// stubResponsesResult is the canned `response` the unmetered wire-shape stub returns (mirrors the
// chat/text stubs): one assistant output_text message and a zeroed usage envelope.
func stubResponsesResult(id string, created int64, model string) OpenResponsesResult {
	completedAt := created
	res := OpenResponsesResult{
		ID:          "resp_" + id,
		Object:      "response",
		CreatedAt:   created,
		CompletedAt: &completedAt,
		Status:      "completed",
		Model:       model,
		Output: []OutputItems{OutputMessage{
			Type:    "message",
			ID:      "msg_" + id,
			Role:    "assistant",
			Status:  "completed",
			Content: []ResponseOutputText{{Type: "output_text", Text: stubReply, Annotations: []any{}}},
		}},
		Usage: ResponsesUsage{},
	}
	res.echoRequestConfig(nil)
	return res
}

// ensure the error type satisfies error for the 400 surface.
var _ error = (*apiInputError)(nil)
