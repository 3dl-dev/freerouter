package core

// transforms.go implements freerouter's MESSAGE-TRANSFORM request prep (parity epic #4):
// OpenRouter's "middle-out" compression. When a conversation's estimated prompt exceeds the
// resolved endpoint's context window, middle-out drops messages from the MIDDLE — keeping the
// system prompt(s), the head, and the tail — so the request fits without losing the framing or
// the most recent turns.
//
// TWO TRIGGER FORMS, one behavior (drop-in compatibility across OpenRouter's API evolution):
//   - LEGACY: the top-level `transforms: ["middle-out"]` array (the historically-documented
//     OpenRouter field). It is not a typed request field, so it rides in ChatCompletionRequest
//     .Extra; requestsMiddleOut reads it there.
//   - CURRENT ORACLE: the `plugins: [{id:"context-compression", engine:"middle-out"}]` entry —
//     how the captured oracle (test/oracle/openrouter/openapi.json ContextCompressionPlugin)
//     now expresses the SAME compression. Also carried in Extra (plugins is untyped).
// Either form enables the identical transformation below.
//
// WHERE IT RUNS (metering boundary — read carefully): applyTransforms runs in routeMetered
// AFTER Resolve (so the resolved candidates' context windows are known) and BEFORE the
// reservation is sized and taken. It is PURE REQUEST PREP: it rewrites req.Messages and returns
// a new request; it touches NO reservation, NO settle, NO release, NO fallback control flow. The
// reservation is then sized off the ALREADY-TRANSFORMED request, and egress sends the
// transformed messages. The six metering-correctness invariants are untouched — transforms
// change WHAT is sent, never HOW it is metered.

import (
	"encoding/json"
	"strings"

	"github.com/3dl-dev/freerouter/internal/catalog"
)

// completionHeadroomTokens is reserved out of the context window for the model's OUTPUT when the
// request did not pin max_tokens. Middle-out targets prompt ≤ (context − headroom) so a
// compressed prompt still leaves room to generate. A conservative fixed reserve; when the client
// sets max_tokens that exact value is used instead (see transformBudget).
const completionHeadroomTokens = 512

// requestsMiddleOut reports whether the request asks for middle-out compression, in EITHER
// supported form (legacy transforms array OR the current context-compression plugin). It reads
// only the untyped Extra long tail — the typed request fields are never involved.
func requestsMiddleOut(req ChatCompletionRequest) bool {
	// Legacy: transforms: ["middle-out", …]
	if v, ok := req.Extra["transforms"]; ok {
		if arr, ok := v.([]any); ok {
			for _, e := range arr {
				if s, ok := e.(string); ok && s == "middle-out" {
					return true
				}
			}
		}
	}
	// Current oracle: plugins: [{id:"context-compression", engine:"middle-out"|absent}]
	for _, p := range pluginEntries(req) {
		if id, _ := p["id"].(string); id == "context-compression" {
			// engine defaults to "middle-out" per the oracle ContextCompressionEngine; an
			// explicit non-middle-out engine we do not implement is treated as a no-op (the
			// request is forwarded unchanged rather than mis-compressed).
			eng, _ := p["engine"].(string)
			if eng == "" || eng == "middle-out" {
				// enabled defaults true; only an explicit false disables it.
				if en, ok := p["enabled"].(bool); ok && !en {
					continue
				}
				return true
			}
		}
	}
	return false
}

// pluginEntries returns the request's `plugins` array as a slice of generic objects (from the
// untyped Extra long tail), or nil. Shared by the transforms and web-search recognizers.
func pluginEntries(req ChatCompletionRequest) []map[string]any {
	v, ok := req.Extra["plugins"]
	if !ok {
		return nil
	}
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(arr))
	for _, e := range arr {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// applyTransforms is the request-prep entry point: if the request asks for middle-out and the
// prompt overflows the resolved context window, it returns a COPY of the request with middle
// messages dropped so it fits; otherwise it returns req unchanged. It is pure (no I/O, no
// metering) and never mutates the caller's slice — a fresh Messages slice is built when it acts.
func applyTransforms(req ChatCompletionRequest, candidates []catalog.Endpoint) ChatCompletionRequest {
	if !requestsMiddleOut(req) {
		return req
	}
	budget := transformBudget(req, candidates)
	if budget <= 0 {
		return req // no known context window to fit into → leave the request untouched
	}
	if estimateMessagesTokens(req.Messages) <= budget {
		return req // already fits — nothing to compress
	}
	req.Messages = middleOutMessages(req.Messages, budget)
	return req
}

// transformBudget is the prompt-token budget middle-out compresses TO: the SMALLEST context
// window among the resolved candidates (so the compressed prompt fits whichever endpoint the
// fallback loop ends up serving), minus completion headroom. When the request pinned max_tokens,
// that exact reserve is used; otherwise completionHeadroomTokens. Returns 0 when no candidate
// declares a context window (unknown → do not compress).
func transformBudget(req ChatCompletionRequest, candidates []catalog.Endpoint) int {
	minCtx := 0
	for _, ep := range candidates {
		if ep.ContextLength <= 0 {
			continue
		}
		if minCtx == 0 || ep.ContextLength < minCtx {
			minCtx = ep.ContextLength
		}
	}
	if minCtx == 0 {
		return 0
	}
	headroom := completionHeadroomTokens
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		headroom = *req.MaxTokens
	}
	budget := minCtx - headroom
	if budget < 0 {
		budget = 0
	}
	return budget
}

// middleOutMessages drops messages from the MIDDLE until the estimate fits `budget`, preserving:
//   - ALL system/developer messages (framing is never dropped), in place; and
//   - the head and tail of the remaining conversational messages (first + last turns kept).
//
// It removes the middle-most droppable (non-system) message repeatedly while more than two
// droppable messages remain and the estimate still overflows. Message ORDER is preserved (a
// dropped message is simply omitted; nothing is reordered), so the surviving transcript reads
// exactly as the original minus its middle. Pure: returns a fresh slice, never mutates input.
func middleOutMessages(msgs []ChatMessage, budget int) []ChatMessage {
	// Indices of droppable (non-system) messages, in order.
	droppable := make([]int, 0, len(msgs))
	for i, m := range msgs {
		if !isSystemRole(m.Role) {
			droppable = append(droppable, i)
		}
	}

	dropped := make(map[int]bool)
	// While we can still drop (keep at least head+tail of the droppable set) and we still
	// overflow, remove the middle-most still-present droppable message.
	remaining := func() []ChatMessage {
		out := make([]ChatMessage, 0, len(msgs)-len(dropped))
		for i, m := range msgs {
			if dropped[i] {
				continue
			}
			out = append(out, m)
		}
		return out
	}
	for len(droppable)-len(dropped) > 2 && estimateMessagesTokens(remaining()) > budget {
		// Present droppable indices, in order.
		present := make([]int, 0, len(droppable))
		for _, idx := range droppable {
			if !dropped[idx] {
				present = append(present, idx)
			}
		}
		mid := present[len(present)/2]
		dropped[mid] = true
	}
	return remaining()
}

// isSystemRole reports whether a role is a framing role middle-out always preserves.
func isSystemRole(role string) bool {
	return role == "system" || role == "developer"
}

// estimateMessagesTokens is a cheap, deterministic prompt-size estimate: the total whitespace-
// delimited word count across every message's TEXT (a scalar string body, or the text parts of a
// multipart content array). It is the same order-of-magnitude heuristic estimateInputTokens uses
// to size the reservation — approximate by design (Settle refunds down to the real metered
// count), and used here only to decide how much middle to drop. Non-text parts (images/files)
// contribute nothing to this text estimate.
func estimateMessagesTokens(msgs []ChatMessage) int {
	n := 0
	for _, m := range msgs {
		n += len(strings.Fields(messageText(m)))
	}
	return n
}

// messageText extracts the plain text of a message: a scalar-string content verbatim, or the
// concatenated `text` parts of a multipart content array. Never returns image/file bytes.
func messageText(m ChatMessage) string {
	if len(m.Content) == 0 {
		return ""
	}
	if m.Content[0] == '"' {
		var s string
		if err := json.Unmarshal(m.Content, &s); err == nil {
			return s
		}
		return ""
	}
	if m.Content[0] != '[' {
		return ""
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(m.Content, &parts); err != nil {
		return ""
	}
	texts := make([]string, 0, len(parts))
	for _, p := range parts {
		if p.Text != "" {
			texts = append(texts, p.Text)
		}
	}
	return strings.Join(texts, " ")
}
