package adapter

import (
	"encoding/json"
	"reflect"
	"strings"
	"sync"
)

// This file is the OpenAI/OpenRouter CHAT WIRE SHAPE the adapter speaks — a mirror of
// oracle §1.2 (MIRROR: byte-compatible for drop-in clients). These are the canonical
// wire types for provider egress; the routing lane (freerouter-ffa) consumes them.
//
// BOUNDARY: Usage carries the vendor's token counts ONLY. usage.cost and usage.is_byok
// are intentionally ABSENT — they are the in-repo meter's to attach at egress
// (oracle §3 MOAT-DIVERGE). The adapter relays tokens; it never prices or stores them.

// ChatRequest is the OpenAI-compatible request (oracle §1.2, MIRROR). The named
// OpenAI-standard and OpenRouter fields are typed; Extra carries any remaining fields
// (plugins, transforms, logit_bias, …) verbatim so nothing a client sends is silently
// dropped before the descriptor's field-map is applied. Structured fields (tools,
// tool_choice, response_format, reasoning, provider) are raw JSON so their exact shape
// is mirrored to the vendor unchanged.
type ChatRequest struct {
	Model            string          `json:"model"`
	Messages         []Message       `json:"messages"`
	Stream           bool            `json:"stream,omitempty"`
	Temperature      *float64        `json:"temperature,omitempty"`
	MaxTokens        *int            `json:"max_tokens,omitempty"`
	TopP             *float64        `json:"top_p,omitempty"`
	Stop             json.RawMessage `json:"stop,omitempty"` // string OR []string per the oracle
	FrequencyPenalty *float64        `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float64        `json:"presence_penalty,omitempty"`
	Seed             *int            `json:"seed,omitempty"`
	Tools            json.RawMessage `json:"tools,omitempty"`
	ToolChoice       json.RawMessage `json:"tool_choice,omitempty"`
	ResponseFormat   json.RawMessage `json:"response_format,omitempty"`
	Reasoning        json.RawMessage `json:"reasoning,omitempty"`
	Provider         json.RawMessage `json:"provider,omitempty"` // OpenRouter provider routing object
	Models           []string        `json:"models,omitempty"`   // OpenRouter fallback model list
	Extra            map[string]any  `json:"-"`                  // passthrough for the long-tail OpenAI/OpenRouter fields
}

// ToMap renders the request as a generic JSON object (typed fields + Extra merged), the
// form the data-driven field-map operates on before egress. Extra keys do not override
// explicitly-typed keys already set.
func (r ChatRequest) ToMap() (map[string]any, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	for k, v := range r.Extra {
		if _, exists := out[k]; !exists {
			out[k] = v
		}
	}
	return out, nil
}

// Message is one chat message, mirroring the oracle §1.2 message object VERBATIM for drop-in
// agentic / tool-calling clients (freerouter-be7). Content is raw JSON so it carries EITHER a
// plain string OR a multipart content-part array unchanged; ToolCalls is raw JSON (an assistant
// tool-call turn); ToolCallID + Name carry a `tool` result message. Any other message field is
// captured into Extra so nothing is dropped before egress — the adapter reshapes none of it.
type Message struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"`
	Name       string          `json:"name,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Extra      map[string]any  `json:"-"` // passthrough for long-tail message fields
}

// TextContent wraps a plain-text message body as the OpenAI `content` scalar (a JSON string).
// Multipart/array content is carried as raw JSON directly (json.RawMessage).
func TextContent(s string) json.RawMessage {
	b, _ := json.Marshal(s)
	return b
}

// UnmarshalJSON decodes the typed message fields AND captures every other key into Extra, so
// nothing a drop-in agentic client sends on a message is silently dropped.
func (m *Message) UnmarshalJSON(data []byte) error {
	type alias Message
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*m = Message(a)

	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	known := messageKnownKeys()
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
// fields reach the vendor verbatim. Extra keys never override an explicitly-typed key.
func (m Message) MarshalJSON() ([]byte, error) {
	type alias Message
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
	messageKeysOnce sync.Once
	messageKeys     map[string]struct{}
)

// messageKnownKeys is the set of json field names typed on Message (excluding the json:"-"
// Extra), derived by reflection so it never drifts from the struct.
func messageKnownKeys() map[string]struct{} {
	messageKeysOnce.Do(func() {
		messageKeys = map[string]struct{}{}
		rt := reflect.TypeOf(Message{})
		for i := 0; i < rt.NumField(); i++ {
			name := strings.Split(rt.Field(i).Tag.Get("json"), ",")[0]
			if name == "" || name == "-" {
				continue
			}
			messageKeys[name] = struct{}{}
		}
	})
	return messageKeys
}

// ChatResponse mirrors object:"chat.completion" (oracle §1.2). Usage holds token counts
// only; no cost/is_byok (that is the meter's, added downstream at egress).
type ChatResponse struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   *Usage   `json:"usage,omitempty"`
}

// Choice mirrors choices[] (non-streaming).
type Choice struct {
	Index        int     `json:"index"`
	Message      Message `json:"message"`
	FinishReason string  `json:"finish_reason"`
}

// Usage is the standard OpenAI token envelope (oracle §1.2). Token counts are RELAYED
// from the vendor, never persisted or priced here. Deliberately no cost / is_byok.
//
// CACHE ACCOUNTING (epic #4): CacheReadTokens / CacheWriteTokens are NORMALIZED cache
// token buckets the router feeds the meter so a cached prompt prices at the cache-read
// rate (the cache DISCOUNT) rather than full input. They are still RELAYED vendor token
// counts — no cost, no is_byok — so the adapter boundary holds (boundary_test tokenizes
// "cache"/"read"/"write", none of which is a metering token). They are decode-derived
// (UnmarshalJSON), never a wire field of their own, hence json:"-".
//
// The normalization invariant UnmarshalJSON establishes: PromptTokens is INCLUSIVE of
// CacheReadTokens (the OpenAI/OpenRouter convention, where usage.prompt_tokens already
// counts the cached prefix). That lets the router split billed-input = PromptTokens −
// CacheReadTokens uniformly, whatever the upstream's native cache dialect was.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`

	// Normalized cache buckets (decode-derived; see the type doc). CacheReadTokens is the
	// cached prompt prefix served from cache; CacheWriteTokens is the prompt written to
	// cache this turn. Both default 0 (no caching) so non-cache upstreams are unaffected.
	CacheReadTokens  int `json:"-"`
	CacheWriteTokens int `json:"-"`
}

// UnmarshalJSON decodes the standard OpenAI usage envelope AND normalizes the vendor's
// cache-token reporting into CacheReadTokens / CacheWriteTokens, tolerating both dialects:
//
//   - OpenAI / DeepInfra / OpenRouter: usage.prompt_tokens_details.{cached_tokens,
//     cache_write_tokens}. Here prompt_tokens ALREADY includes the cached prefix, so
//     PromptTokens is left as-is (already inclusive).
//   - Anthropic-native: cache_read_input_tokens / cache_creation_input_tokens alongside
//     input_tokens/output_tokens (where input_tokens EXCLUDES the cache). We map those to
//     PromptTokens/CompletionTokens if the OpenAI names were absent, then add the cached
//     read back into PromptTokens so the inclusive-prompt invariant holds universally.
//
// Unknown/absent cache fields leave the buckets at 0 — a non-caching round-trip decodes
// exactly as before this change.
func (u *Usage) UnmarshalJSON(data []byte) error {
	type alias Usage
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*u = Usage(a)

	var raw struct {
		InputTokens         *int `json:"input_tokens"`
		OutputTokens        *int `json:"output_tokens"`
		CacheReadInput      *int `json:"cache_read_input_tokens"`
		CacheCreationInput  *int `json:"cache_creation_input_tokens"`
		PromptTokensDetails *struct {
			CachedTokens     int `json:"cached_tokens"`
			CacheWriteTokens int `json:"cache_write_tokens"`
		} `json:"prompt_tokens_details"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	switch {
	case raw.PromptTokensDetails != nil:
		// OpenAI-style: prompt_tokens already inclusive of cached_tokens — no adjustment.
		u.CacheReadTokens = raw.PromptTokensDetails.CachedTokens
		u.CacheWriteTokens = raw.PromptTokensDetails.CacheWriteTokens
	case raw.CacheReadInput != nil || raw.CacheCreationInput != nil:
		// Anthropic-native: normalize onto the OpenAI-shaped, cache-inclusive envelope.
		if raw.CacheReadInput != nil {
			u.CacheReadTokens = *raw.CacheReadInput
		}
		if raw.CacheCreationInput != nil {
			u.CacheWriteTokens = *raw.CacheCreationInput
		}
		if u.PromptTokens == 0 && raw.InputTokens != nil {
			u.PromptTokens = *raw.InputTokens
		}
		if u.CompletionTokens == 0 && raw.OutputTokens != nil {
			u.CompletionTokens = *raw.OutputTokens
		}
		// input_tokens EXCLUDES the cache; make PromptTokens inclusive to match OpenAI.
		u.PromptTokens += u.CacheReadTokens
	}

	if u.TotalTokens == 0 && (u.PromptTokens != 0 || u.CompletionTokens != 0) {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	return nil
}

// ChatChunk mirrors object:"chat.completion.chunk" for SSE streaming (oracle §1.2, MIRROR).
// Usage is the OpenAI streaming usage envelope carried on the FINAL chunk when the vendor
// honors stream_options.include_usage — token counts only, so the router can Settle the
// stream against provider-reported counts (contract CONTRACT-STREAM-2). It is nil on every
// content chunk. Like the non-streaming envelope it carries NO cost/is_byok — those are the
// meter's, attached by the router at egress from the seam's settled result.
type ChatChunk struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Created int64         `json:"created"`
	Model   string        `json:"model"`
	Choices []ChunkChoice `json:"choices"`
	Usage   *Usage        `json:"usage,omitempty"`
}

// ChunkChoice carries a streaming delta.
type ChunkChoice struct {
	Index        int     `json:"index"`
	Delta        Delta   `json:"delta"`
	FinishReason *string `json:"finish_reason"`
}

// Delta is the incremental content of a streaming choice, mirroring the oracle §1.2 streaming
// `choices[].delta` VERBATIM for drop-in agentic STREAMING clients (freerouter-832):
//   - Role opens the assistant turn; Content carries the incremental text fragment.
//   - ToolCalls is the raw JSON array-of-partials a STREAMED assistant tool-call turn arrives
//     as — passed through unchanged; the client re-assembles the fragments across chunks. The
//     adapter reshapes none of it (pure translation; no metering fields).
//
// Any other streaming delta field the oracle emits (e.g. a reasoning or refusal delta) is
// captured verbatim into Extra so nothing an agentic client relies on is silently dropped
// (unknown-field tolerant, mirroring Message's Extra).
type Delta struct {
	Role      string          `json:"role,omitempty"`
	Content   string          `json:"content,omitempty"`
	ToolCalls json.RawMessage `json:"tool_calls,omitempty"`
	Extra     map[string]any  `json:"-"` // passthrough for long-tail streaming delta fields
}

// UnmarshalJSON decodes the typed delta fields AND captures every other key into Extra, so
// nothing a drop-in agentic client's stream carries on a delta is silently dropped.
func (d *Delta) UnmarshalJSON(data []byte) error {
	type alias Delta
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*d = Delta(a)

	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	known := deltaKnownKeys()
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
func (d Delta) MarshalJSON() ([]byte, error) {
	type alias Delta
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
	deltaKeysOnce sync.Once
	deltaKeys     map[string]struct{}
)

// deltaKnownKeys is the set of json field names typed on Delta (excluding the json:"-" Extra),
// derived by reflection so it never drifts from the struct.
func deltaKnownKeys() map[string]struct{} {
	deltaKeysOnce.Do(func() {
		deltaKeys = map[string]struct{}{}
		rt := reflect.TypeOf(Delta{})
		for i := 0; i < rt.NumField(); i++ {
			name := strings.Split(rt.Field(i).Tag.Get("json"), ",")[0]
			if name == "" || name == "-" {
				continue
			}
			deltaKeys[name] = struct{}{}
		}
	})
	return deltaKeys
}
