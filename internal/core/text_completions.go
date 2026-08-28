package core

// text_completions.go is freerouter's LEGACY text-completions surface (POST /completions,
// OpenAI's pre-chat prompt-based endpoint). OpenRouter mirrors the OpenAI shape; the oracle
// OpenAPI does NOT declare /completions, so its wire shape is conformed to the OpenAI-compatible
// text_completion contract (see internal/parity/text_completions_parity_test.go — marked
// unverified-vs-oracle there).
//
// IMPLEMENTATION APPROACH — chat-path reuse (so metering + routing prefs + fallback all apply):
// the legacy {prompt, model, …} is translated into an internal single-user-message chat request
// and driven through the SAME metered machinery as chat (routeMetered → reserve → egress →
// settle), then the served chat response is reshaped to the legacy text_completion envelope
// (choices[].text). There is NO separate unmetered path — a legacy completion is un-bypassably
// metered exactly like a chat completion, and the six metering-correctness invariants hold
// because this reuses routeMetered verbatim (only the response SHAPE differs, via the
// legacyEncoder passed through the responseEncoder seam in nonStreamMetered/streamMetered).

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"sync"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// TextCompletionRequest mirrors the OpenAI legacy /completions request. Prompt is raw JSON so it
// carries EITHER a string OR an array of strings unchanged. The OpenAI sampling controls and the
// OpenRouter routing directives (provider/models) are typed and threaded into the chat request;
// any other field is captured into Extra so nothing a drop-in client sends is dropped.
type TextCompletionRequest struct {
	Model            string          `json:"model"`
	Prompt           json.RawMessage `json:"prompt"`
	Stream           bool            `json:"stream,omitempty"`
	MaxTokens        *int            `json:"max_tokens,omitempty"`
	Temperature      *float64        `json:"temperature,omitempty"`
	TopP             *float64        `json:"top_p,omitempty"`
	Stop             json.RawMessage `json:"stop,omitempty"`
	FrequencyPenalty *float64        `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float64        `json:"presence_penalty,omitempty"`
	Seed             *int            `json:"seed,omitempty"`
	Provider         json.RawMessage `json:"provider,omitempty"`
	Models           []string        `json:"models,omitempty"`

	Extra map[string]any `json:"-"`
}

// UnmarshalJSON decodes the typed fields AND captures every other top-level key into Extra.
func (r *TextCompletionRequest) UnmarshalJSON(data []byte) error {
	type alias TextCompletionRequest
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*r = TextCompletionRequest(a)

	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	known := textCompletionRequestKnownKeys()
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
	textReqKeysOnce sync.Once
	textReqKeys     map[string]struct{}
)

func textCompletionRequestKnownKeys() map[string]struct{} {
	textReqKeysOnce.Do(func() {
		textReqKeys = map[string]struct{}{}
		rt := reflect.TypeOf(TextCompletionRequest{})
		for i := 0; i < rt.NumField(); i++ {
			name := strings.Split(rt.Field(i).Tag.Get("json"), ",")[0]
			if name == "" || name == "-" {
				continue
			}
			textReqKeys[name] = struct{}{}
		}
	})
	return textReqKeys
}

// TextCompletionResponse mirrors the OpenAI legacy object:"text_completion" response. Usage is
// the metered envelope with the moat cost/is_byok. system_fingerprint is present-but-null (a
// router has no single stable backend), mirroring the chat envelope.
type TextCompletionResponse struct {
	ID                 string                 `json:"id"`
	Object             string                 `json:"object"` // "text_completion"
	Created            int64                  `json:"created"`
	Model              string                 `json:"model"`
	Choices            []TextCompletionChoice `json:"choices"`
	Usage              MeteredUsage           `json:"usage"`
	SystemFingerprint  *string                `json:"system_fingerprint"`
	FreeRouterMetadata *FreeRouterMetadata    `json:"freerouter_metadata,omitempty"`
}

// TextCompletionChoice mirrors the legacy choices[] entry: `text` instead of a chat message.
type TextCompletionChoice struct {
	Text         string           `json:"text"`
	Index        int              `json:"index"`
	FinishReason string           `json:"finish_reason"`
	Logprobs     *json.RawMessage `json:"logprobs"` // present-but-null (no logprobs support)
}

// TextCompletionChunk mirrors the legacy streaming object:"text_completion" chunk.
type TextCompletionChunk struct {
	ID                 string                      `json:"id"`
	Object             string                      `json:"object"` // "text_completion"
	Created            int64                       `json:"created"`
	Model              string                      `json:"model"`
	Choices            []TextCompletionChunkChoice `json:"choices"`
	Usage              *MeteredUsage               `json:"usage,omitempty"`
	FreeRouterMetadata *FreeRouterMetadata         `json:"freerouter_metadata,omitempty"`
}

// TextCompletionChunkChoice is one streamed legacy choice: an incremental `text` fragment.
type TextCompletionChunkChoice struct {
	Text         string  `json:"text"`
	Index        int     `json:"index"`
	FinishReason *string `json:"finish_reason"`
}

// handleTextCompletions serves POST /completions. It validates + translates the legacy request
// into a single-user-message chat request and drives it through the SAME metered path as chat
// (routeMetered with the legacyEncoder → text_completion response shape). When the gateway is the
// unmetered wire-shape stub, it returns a canned text_completion (mirroring the chat stub).
func handleTextCompletions(w http.ResponseWriter, r *http.Request, cfg *Config) {
	var req TextCompletionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}
	if len(req.Prompt) == 0 || string(req.Prompt) == "null" {
		writeAPIError(w, http.StatusBadRequest, "prompt is required")
		return
	}
	promptText, ok := legacyPromptText(req.Prompt)
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "prompt must be a string or array of strings")
		return
	}

	chatReq := req.toChatRequest(promptText)

	// Real metered routing when the seam + catalog are wired: reuse routeMetered's whole
	// Resolve→Reserve→Credential→egress→Settle lifecycle, only reshaping the response.
	if cfg.metered() {
		routeMetered(w, r, cfg, chatReq, legacyEncoder{})
		return
	}

	// Unmetered wire-shape stub (mirrors the chat stub): no routing, no upstream, no metering.
	model := req.Model
	if model == "" {
		model = "freerouter/skeleton"
	}
	if req.Stream {
		streamTextStub(w, cfg, model)
		return
	}
	writeJSON(w, http.StatusOK, TextCompletionResponse{
		ID:      cfg.newID(),
		Object:  "text_completion",
		Created: cfg.now().Unix(),
		Model:   model,
		Choices: []TextCompletionChoice{{Text: stubReply, Index: 0, FinishReason: "stop"}},
		Usage:   MeteredUsage{},
	})
}

// toChatRequest translates the legacy request into an internal chat request with a SINGLE user
// message carrying the prompt, threading the sampling controls and the OpenRouter routing
// directives so billing, routing prefs, and fallback all apply through the shared chat path.
func (r TextCompletionRequest) toChatRequest(promptText string) ChatCompletionRequest {
	return ChatCompletionRequest{
		Model:            r.Model,
		Messages:         []ChatMessage{{Role: "user", Content: TextContent(promptText)}},
		Stream:           r.Stream,
		MaxTokens:        r.MaxTokens,
		Temperature:      r.Temperature,
		TopP:             r.TopP,
		Stop:             r.Stop,
		FrequencyPenalty: r.FrequencyPenalty,
		PresencePenalty:  r.PresencePenalty,
		Seed:             r.Seed,
		Provider:         r.Provider,
		Models:           r.Models,
		Extra:            r.Extra,
	}
}

// legacyPromptText renders the legacy `prompt` (string OR array of strings) into a single prompt
// string. An array is joined with newlines (a single completion over the concatenation); a
// non-string/non-string-array shape (e.g. a token-id array) is rejected as a 400.
func legacyPromptText(raw json.RawMessage) (string, bool) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, true
	}
	var arr []string
	if json.Unmarshal(raw, &arr) == nil {
		return strings.Join(arr, "\n"), true
	}
	return "", false
}

// toTextCompletionResponse reshapes the served chat choices into the legacy text_completion
// envelope: each choice's message content becomes choices[].text. Usage + served metadata are
// the meter's/router's, relayed unchanged.
func toTextCompletionResponse(id string, created int64, model string, choices []adapter.Choice, usage MeteredUsage, meta *FreeRouterMetadata) TextCompletionResponse {
	out := make([]TextCompletionChoice, len(choices))
	for i, c := range choices {
		out[i] = TextCompletionChoice{
			Text:         messageContentText(c.Message.Content),
			Index:        c.Index,
			FinishReason: c.FinishReason,
		}
	}
	return TextCompletionResponse{
		ID:                 id,
		Object:             "text_completion",
		Created:            created,
		Model:              model,
		Choices:            out,
		Usage:              usage,
		FreeRouterMetadata: meta,
	}
}

// toTextCompletionChunk reshapes a streamed chat chunk (or the terminal usage chunk) into the
// legacy text_completion streaming envelope. When chunkChoices is nil it is the terminal chunk
// (empty choices, carrying usage + served metadata).
func toTextCompletionChunk(id string, created int64, model string, chunkChoices []adapter.ChunkChoice, usage *MeteredUsage, meta *FreeRouterMetadata) TextCompletionChunk {
	out := make([]TextCompletionChunkChoice, len(chunkChoices))
	for i, c := range chunkChoices {
		out[i] = TextCompletionChunkChoice{
			Text:         c.Delta.Content,
			Index:        c.Index,
			FinishReason: c.FinishReason,
		}
	}
	return TextCompletionChunk{
		ID:                 id,
		Object:             "text_completion",
		Created:            created,
		Model:              model,
		Choices:            out,
		Usage:              usage,
		FreeRouterMetadata: meta,
	}
}

// messageContentText extracts the plain text of a chat message content (string OR a multipart
// content-part array). For an array it concatenates the text parts; a non-text content yields "".
func messageContentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "text" {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return ""
}

// streamTextStub emits the canned reply as legacy text_completion SSE chunks (unmetered stub).
func streamTextStub(w http.ResponseWriter, cfg *Config, model string) {
	sse, err := newSSEWriter(w)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "streaming unsupported by this host")
		return
	}
	id := cfg.newID()
	created := cfg.now().Unix()
	emit := func(text string, finish *string) {
		chunk := TextCompletionChunk{
			ID:      id,
			Object:  "text_completion",
			Created: created,
			Model:   model,
			Choices: []TextCompletionChunkChoice{{Text: text, Index: 0, FinishReason: finish}},
		}
		b, _ := json.Marshal(chunk)
		_ = sse.writeData(string(b))
	}
	for i, word := range strings.Fields(stubReply) {
		content := word
		if i > 0 {
			content = " " + word
		}
		emit(content, nil)
	}
	stop := "stop"
	emit("", &stop)
	_ = sse.writeDone()
}
