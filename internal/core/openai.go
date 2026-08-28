package core

import (
	"encoding/json"
	"reflect"
	"strings"
	"sync"
)

// This file mirrors the OpenAI / OpenRouter Chat Completions WIRE SHAPE only.
// See docs/design/openrouter-oracle.md §1.2 — the oracle is authoritative for
// field names and shapes; freerouter copies them verbatim for drop-in client
// compatibility and diverges only for the moat.
//
// SCOPE (freerouter-daf): the request mirrors oracle §1.2 for real drop-in
// compatibility. The OpenAI-standard scalar/structured fields a client sends
// (temperature, top_p, max_tokens, stop, frequency/presence_penalty, seed, tools,
// tool_choice, response_format) and the OpenRouter routing directives (`provider`
// object, `models` fallback array, `reasoning`) are typed here and threaded
// router→adapter→upstream. Everything else a client sends — plugins, transforms,
// logit_bias, metadata, … — is captured verbatim into Extra (unknown-field
// tolerant), so nothing is silently dropped before the descriptor's field-map runs.
//
// MOAT / BOUNDARY: usage.cost and usage.is_byok are deliberately ABSENT from the
// stub. Per the meter boundary, freerouter never computes cost or meters tokens —
// those are the meter's and attach at egress through the in-repo meter
// (oracle.md §3, MOAT-DIVERGE). The stub returns only the standard token-count
// envelope with zeroed counts; it stands up no usage table and no balance column.

// ChatCompletionRequest mirrors the oracle §1.2 request. The named OpenAI/OpenRouter
// fields a drop-in client sends are typed; any remaining field is captured verbatim in
// Extra so nothing is dropped before egress. Structured fields (tools, tool_choice,
// response_format, reasoning, provider) are held as raw JSON so their exact shape is
// mirrored to the upstream unchanged — freerouter reshapes none of them.
type ChatCompletionRequest struct {
	Model    string        `json:"model"`
	Messages []ChatMessage `json:"messages"`
	Stream   bool          `json:"stream,omitempty"`

	// OpenAI-standard sampling / generation controls (oracle §1.2, MIRROR).
	Temperature      *float64        `json:"temperature,omitempty"`
	TopP             *float64        `json:"top_p,omitempty"`
	MaxTokens        *int            `json:"max_tokens,omitempty"`
	Stop             json.RawMessage `json:"stop,omitempty"` // string OR []string per the oracle
	FrequencyPenalty *float64        `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float64        `json:"presence_penalty,omitempty"`
	Seed             *int            `json:"seed,omitempty"`

	// Structured OpenAI fields — passed through verbatim (raw JSON), never reshaped.
	Tools          json.RawMessage `json:"tools,omitempty"`
	ToolChoice     json.RawMessage `json:"tool_choice,omitempty"`
	ResponseFormat json.RawMessage `json:"response_format,omitempty"`

	// OpenRouter-specific routing directives (oracle §1.2 / §1.4). `provider` (routing
	// prefs) and `models` (fallback list) are honored where they map to catalog routing
	// and otherwise passed through; `reasoning` is reasoning-model config, passed through.
	Reasoning json.RawMessage `json:"reasoning,omitempty"`
	Provider  json.RawMessage `json:"provider,omitempty"`
	Models    []string        `json:"models,omitempty"`

	// Extra carries every other field the client sent (plugins, transforms, logit_bias,
	// metadata, …) verbatim, so a drop-in request loses nothing. Populated by UnmarshalJSON.
	Extra map[string]any `json:"-"`
}

// UnmarshalJSON decodes the typed oracle fields AND captures every other top-level key
// into Extra, so nothing a drop-in client sends is silently dropped (unknown-field
// tolerant). Known keys (those with a json tag on the struct) are removed from Extra —
// they are threaded via their typed fields instead.
func (r *ChatCompletionRequest) UnmarshalJSON(data []byte) error {
	type alias ChatCompletionRequest
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*r = ChatCompletionRequest(a)

	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	known := chatRequestKnownKeys()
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
	chatReqKeysOnce sync.Once
	chatReqKeys     map[string]struct{}
)

// chatRequestKnownKeys is the set of json field names typed on ChatCompletionRequest
// (excluding the json:"-" Extra), derived by reflection so it never drifts from the struct.
func chatRequestKnownKeys() map[string]struct{} {
	chatReqKeysOnce.Do(func() {
		chatReqKeys = map[string]struct{}{}
		rt := reflect.TypeOf(ChatCompletionRequest{})
		for i := 0; i < rt.NumField(); i++ {
			name := strings.Split(rt.Field(i).Tag.Get("json"), ",")[0]
			if name == "" || name == "-" {
				continue
			}
			chatReqKeys[name] = struct{}{}
		}
	})
	return chatReqKeys
}

// ChatMessage is one message in the conversation, mirroring the oracle §1.2 message object
// VERBATIM for drop-in agentic / tool-calling clients (freerouter-be7):
//   - Content is raw JSON so it carries EITHER a plain string OR a multipart content-part
//     array unchanged — the oracle allows both and freerouter reshapes neither.
//   - ToolCalls is raw JSON (an assistant tool-call turn), passed through without reshaping.
//   - ToolCallID + Name carry a `tool` result message back to the model.
//
// Any other field a client puts on a message is captured verbatim into Extra so nothing is
// dropped (unknown-field tolerant, mirroring the top-level request's Extra).
type ChatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"`
	Name       string          `json:"name,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`

	// Extra carries every other field the message carried (the long-tail message fields a
	// drop-in agentic client may send) verbatim. Populated by UnmarshalJSON, re-emitted by
	// MarshalJSON, so a message loses nothing on the router→adapter→upstream round-trip.
	Extra map[string]any `json:"-"`
}

// TextContent wraps a plain-text message body as the OpenAI `content` scalar (a JSON string).
// Multipart/array content is carried as raw JSON directly (json.RawMessage).
func TextContent(s string) json.RawMessage {
	b, _ := json.Marshal(s)
	return b
}

// UnmarshalJSON decodes the typed oracle message fields AND captures every other key into
// Extra, so nothing a drop-in agentic client sends on a message is silently dropped.
func (m *ChatMessage) UnmarshalJSON(data []byte) error {
	type alias ChatMessage
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*m = ChatMessage(a)

	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	known := chatMessageKnownKeys()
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
		m.Extra = extra
	}
	return nil
}

// MarshalJSON emits the typed fields and merges Extra back in, so the long-tail message
// fields reach the upstream verbatim. Extra keys never override an explicitly-typed key.
func (m ChatMessage) MarshalJSON() ([]byte, error) {
	type alias ChatMessage
	b, err := json.Marshal(alias(m))
	if err != nil {
		return nil, err
	}
	if len(m.Extra) == 0 {
		return b, nil
	}
	var merged map[string]json.RawMessage
	if err := json.Unmarshal(b, &merged); err != nil {
		return nil, err
	}
	for k, v := range m.Extra {
		if _, exists := merged[k]; exists {
			continue
		}
		vb, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		merged[k] = vb
	}
	return json.Marshal(merged)
}

var (
	chatMsgKeysOnce sync.Once
	chatMsgKeys     map[string]struct{}
)

// chatMessageKnownKeys is the set of json field names typed on ChatMessage (excluding the
// json:"-" Extra), derived by reflection so it never drifts from the struct.
func chatMessageKnownKeys() map[string]struct{} {
	chatMsgKeysOnce.Do(func() {
		chatMsgKeys = map[string]struct{}{}
		rt := reflect.TypeOf(ChatMessage{})
		for i := 0; i < rt.NumField(); i++ {
			name := strings.Split(rt.Field(i).Tag.Get("json"), ",")[0]
			if name == "" || name == "-" {
				continue
			}
			chatMsgKeys[name] = struct{}{}
		}
	})
	return chatMsgKeys
}

// ChatCompletionResponse mirrors object:"chat.completion" (oracle.md §1.2).
type ChatCompletionResponse struct {
	ID      string                 `json:"id"`
	Object  string                 `json:"object"`
	Created int64                  `json:"created"`
	Model   string                 `json:"model"`
	Choices []ChatCompletionChoice `json:"choices"`
	Usage   Usage                  `json:"usage"`
}

// ChatCompletionChoice mirrors choices[] (non-streaming).
type ChatCompletionChoice struct {
	Index        int         `json:"index"`
	Message      ChatMessage `json:"message"`
	FinishReason string      `json:"finish_reason"`
}

// Usage mirrors the standard token envelope. NOTE: cost and is_byok are
// intentionally omitted — they are metered at egress, not computed here.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// MeteredUsage is the token envelope PLUS the seam's settled cost/is_byok, emitted only
// on the metered egress path's final response/usage chunk (oracle §1.2 usage with the
// MOAT-DIVERGE cost/is_byok, contract CONTRACT-EGRESS-3 / CONTRACT-STREAM-3). Both extra
// values are the LINKED METER's settled numbers, relayed verbatim — freerouter never
// computes them. The skeleton (unmetered) path never emits this type, so the boundary
// guard TestNoMeteringLeak still holds for the stub.
type MeteredUsage struct {
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	TotalTokens      int     `json:"total_tokens"`
	Cost             float64 `json:"cost"`
	IsBYOK           bool    `json:"is_byok"`
	// PromptTokensDetails surfaces cache accounting (epic #4) shaped to the oracle
	// ChatUsage.prompt_tokens_details object: cached_tokens (the cached prompt prefix,
	// priced at the cache-read rate — the DISCOUNT) and cache_write_tokens (tokens written
	// to cache this turn). Present ONLY when the served endpoint reported cache activity, so
	// a non-caching completion's usage envelope is byte-identical to before (omitempty). The
	// cost field already reflects the discount — cost is the meter's settled number, priced
	// with cache-read tokens at the cache-read rate, never recomputed here.
	PromptTokensDetails *PromptTokensDetails `json:"prompt_tokens_details,omitempty"`
}

// PromptTokensDetails mirrors the oracle ChatUsage.prompt_tokens_details object. Only the
// cache fields freerouter accounts for are surfaced; both are oracle-declared integer
// fields, so emitting them adds no divergent field name (parity-conformant).
type PromptTokensDetails struct {
	CachedTokens     int `json:"cached_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
}

// ChatCompletionChunk mirrors object:"chat.completion.chunk" for SSE streaming
// (oracle.md §1.2 — MIRROR, byte-compatible required). Usage is nil on content chunks and
// carries the seam-settled envelope on the terminal usage chunk (CONTRACT-STREAM-3).
// FreeRouterMetadata is nil on content chunks and carries the served-provider indicator on
// the terminal chunk (routing-engine §5), so a streaming client also learns the served
// endpoint. This is our renamed field — the oracle's equivalent is
// `ChatStreamChunk.openrouter_metadata`; freerouter serves it as `freerouter_metadata`
// instead so the wire response never carries a competitor's brand (the one deliberate,
// operator-approved name divergence from the parity oracle — the SHAPE stays conformant).
type ChatCompletionChunk struct {
	ID                 string                      `json:"id"`
	Object             string                      `json:"object"`
	Created            int64                       `json:"created"`
	Model              string                      `json:"model"`
	Choices            []ChatCompletionChunkChoice `json:"choices"`
	Usage              *MeteredUsage               `json:"usage,omitempty"`
	FreeRouterMetadata *FreeRouterMetadata         `json:"freerouter_metadata,omitempty"`
}

// FreeRouterMetadata mirrors the SHAPE of the oracle `OpenRouterMetadata` schema (referenced
// by both ChatResult and ChatStreamChunk as `openrouter_metadata`), served under the field
// name `freerouter_metadata` — freerouter's one deliberate, operator-approved brand
// divergence from the parity oracle: the name drops the competitor brand, the shape stays
// oracle-conformant. It is the SERVED-PROVIDER indicator (routing-engine §5):
// endpoints.available lists the resolved candidate endpoints and the one with selected==true
// is the endpoint that ACTUALLY served — its `provider` is the served vendor (and its
// `model` the served model id). A bare top-level `provider` is NOT an oracle
// ChatResult/ChatStreamChunk field, so this metadata object is the parity-conformant way to
// surface the served endpoint on both response shapes.
type FreeRouterMetadata struct {
	Requested string            `json:"requested"`
	Strategy  string            `json:"strategy"`
	Region    *string           `json:"region"`
	Summary   string            `json:"summary"`
	Attempt   int               `json:"attempt"`
	IsBYOK    bool              `json:"is_byok"`
	Endpoints EndpointsMetadata `json:"endpoints"`
}

// EndpointsMetadata mirrors the oracle `EndpointsMetadata`: the resolved candidate set and
// its size. `available[selected]` names the served endpoint.
type EndpointsMetadata struct {
	Total     int            `json:"total"`
	Available []EndpointInfo `json:"available"`
}

// EndpointInfo mirrors the oracle `EndpointInfo`: one candidate endpoint. `provider` is the
// serving vendor, `model` the served model id, `selected` marks the endpoint that served.
type EndpointInfo struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Selected bool   `json:"selected"`
}

// ChatCompletionChunkChoice carries a streaming delta.
type ChatCompletionChunkChoice struct {
	Index        int       `json:"index"`
	Delta        ChatDelta `json:"delta"`
	FinishReason *string   `json:"finish_reason"`
}

// ChatDelta is the incremental content of a streaming choice, mirroring the oracle §1.2
// streaming `choices[].delta` VERBATIM for drop-in agentic STREAMING clients (freerouter-832):
//   - Role opens the assistant turn; Content carries the incremental text fragment.
//   - ToolCalls is the raw JSON array-of-partials a STREAMED assistant tool-call turn arrives
//     as — relayed through to the client unchanged; the client re-assembles the fragments
//     across chunks. freerouter reshapes none of it and adds no metering fields here.
//
// Any other streaming delta field the oracle emits (e.g. a reasoning or refusal delta) is
// captured verbatim into Extra so nothing an agentic client relies on is silently dropped
// (unknown-field tolerant, mirroring ChatMessage's Extra).
type ChatDelta struct {
	Role      string          `json:"role,omitempty"`
	Content   string          `json:"content,omitempty"`
	ToolCalls json.RawMessage `json:"tool_calls,omitempty"`
	Extra     map[string]any  `json:"-"` // passthrough for long-tail streaming delta fields
}

// UnmarshalJSON decodes the typed delta fields AND captures every other key into Extra, so
// nothing a drop-in agentic client's stream carries on a delta is silently dropped.
func (d *ChatDelta) UnmarshalJSON(data []byte) error {
	type alias ChatDelta
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*d = ChatDelta(a)

	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	known := chatDeltaKnownKeys()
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
		d.Extra = extra
	}
	return nil
}

// MarshalJSON emits the typed fields and merges Extra back in, so long-tail streaming delta
// fields reach the client verbatim. Extra keys never override an explicitly-typed key.
func (d ChatDelta) MarshalJSON() ([]byte, error) {
	type alias ChatDelta
	b, err := json.Marshal(alias(d))
	if err != nil {
		return nil, err
	}
	if len(d.Extra) == 0 {
		return b, nil
	}
	var merged map[string]json.RawMessage
	if err := json.Unmarshal(b, &merged); err != nil {
		return nil, err
	}
	for k, v := range d.Extra {
		if _, exists := merged[k]; exists {
			continue
		}
		vb, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		merged[k] = vb
	}
	return json.Marshal(merged)
}

var (
	chatDeltaKeysOnce sync.Once
	chatDeltaKeys     map[string]struct{}
)

// chatDeltaKnownKeys is the set of json field names typed on ChatDelta (excluding the
// json:"-" Extra), derived by reflection so it never drifts from the struct.
func chatDeltaKnownKeys() map[string]struct{} {
	chatDeltaKeysOnce.Do(func() {
		chatDeltaKeys = map[string]struct{}{}
		rt := reflect.TypeOf(ChatDelta{})
		for i := 0; i < rt.NumField(); i++ {
			name := strings.Split(rt.Field(i).Tag.Get("json"), ",")[0]
			if name == "" || name == "-" {
				continue
			}
			chatDeltaKeys[name] = struct{}{}
		}
	})
	return chatDeltaKeys
}

// APIError mirrors the oracle error envelope {error:{code,message}} (oracle.md §1.2).
type APIError struct {
	Error APIErrorBody `json:"error"`
}

// APIErrorBody is the body of an API error.
type APIErrorBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}
