package core

import (
	"encoding/json"
	"net/http"
	"strings"
)

// stubReply is the canned assistant content the skeleton returns. There is NO
// business logic here: no provider routing, no upstream call, no metering. The
// Core/routing lane (freerouter-ffa) replaces this body with real routing that
// egresses THROUGH the meter; the skeleton exists only to prove the wire shape and the
// portable-core/host-adapter seam end-to-end.
const stubReply = "freerouter skeleton: routing and forge-metered egress are not wired yet."

// handleChatCompletions serves POST /chat/completions as an OpenAI/OpenRouter
// wire-compatible STUB (oracle.md §1.2). It honors stream:true with real SSE so the
// serverless streaming seam is exercised from day one, but the content is canned.
func handleChatCompletions(w http.ResponseWriter, r *http.Request, cfg *Config) {
	var req ChatCompletionRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}
	if len(req.Messages) == 0 {
		writeAPIError(w, http.StatusBadRequest, "messages is required")
		return
	}

	// Real metered routing when the seam + catalog are wired; the stub below runs only in
	// the wire-shape foundation mode (routing.go owns the un-bypassable egress lifecycle).
	if cfg.metered() {
		routeMetered(w, r, cfg, req, chatEncoder{})
		return
	}

	model := req.Model
	if model == "" {
		model = "freerouter/skeleton"
	}

	if req.Stream {
		streamStub(w, cfg, model)
		return
	}

	resp := ChatCompletionResponse{
		ID:      cfg.newID(),
		Object:  "chat.completion",
		Created: cfg.now().Unix(),
		Model:   model,
		Choices: []ChatCompletionChoice{{
			Index:        0,
			Message:      ChatMessage{Role: "assistant", Content: TextContent(stubReply)},
			FinishReason: "stop",
		}},
		// Zeroed envelope only. Real token accounting + cost + is_byok are
		// metered at egress; the skeleton computes none of them.
		Usage: Usage{},
	}
	writeJSON(w, http.StatusOK, resp)
}

// streamStub emits the canned reply as SSE chunks, flushing per event, then the
// terminal [DONE]. This proves the flush-per-event streaming seam (inherited from
// forge, see sse.go) works through the portable core on any host.
func streamStub(w http.ResponseWriter, cfg *Config, model string) {
	sse, err := newSSEWriter(w)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "streaming unsupported by this host")
		return
	}
	id := cfg.newID()
	created := cfg.now().Unix()

	emit := func(delta ChatDelta, finish *string) {
		chunk := ChatCompletionChunk{
			ID:      id,
			Object:  "chat.completion.chunk",
			Created: created,
			Model:   model,
			Choices: []ChatCompletionChunkChoice{{Index: 0, Delta: delta, FinishReason: finish}},
		}
		b, _ := json.Marshal(chunk)
		_ = sse.writeData(string(b))
	}

	// First chunk carries the role, then one chunk per whitespace-delimited word
	// so the client observes true incremental delivery.
	emit(ChatDelta{Role: "assistant"}, nil)
	for i, word := range strings.Fields(stubReply) {
		content := word
		if i > 0 {
			content = " " + word
		}
		emit(ChatDelta{Content: content}, nil)
	}
	stop := "stop"
	emit(ChatDelta{}, &stop)
	_ = sse.writeDone()
}
