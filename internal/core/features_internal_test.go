package core

// features_internal_test.go: white-box unit tests for the epic #4 request-prep primitives —
// middle-out message compression, web-search recognition, and multimodal ingress validation.
// These exercise the pure functions directly (no HTTP, no meter) so the transform LOGIC is
// pinned precisely; the metered end-to-end proofs live in features_e2e_test.go.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/internal/catalog"
)

// rawJSON wraps a JSON literal as message content (a content-part array).
func rawJSON(s string) json.RawMessage { return json.RawMessage(s) }

// mkMsg builds a message with a scalar-string content of `words` space-separated tokens, tagged
// with a unique marker as the first token so a test can identify which messages survived.
func mkMsg(role, marker string, words int) ChatMessage {
	toks := make([]string, 0, words)
	toks = append(toks, marker)
	for i := 1; i < words; i++ {
		toks = append(toks, "w")
	}
	return ChatMessage{Role: role, Content: TextContent(strings.Join(toks, " "))}
}

// hasMarker reports whether any message's text starts with the marker token.
func hasMarker(msgs []ChatMessage, marker string) bool {
	for _, m := range msgs {
		if strings.HasPrefix(messageText(m), marker) {
			return true
		}
	}
	return false
}

func smallCtxCandidates(ctx int) []catalog.Endpoint {
	return []catalog.Endpoint{{Key: "v|m", Vendor: "v", ContextLength: ctx}}
}

// TestMiddleOut_DropsMiddleKeepsSystemHeadTail: a conversation that overflows the context is
// compressed by dropping MIDDLE turns while the system prompt, the first turn, and the last turn
// survive — and the result fits the budget.
func TestMiddleOut_DropsMiddleKeepsSystemHeadTail(t *testing.T) {
	msgs := []ChatMessage{mkMsg("system", "SYS", 4)}
	for i := 0; i < 10; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, mkMsg(role, markerFor(i), 20)) // ~20 words each → ~200 total
	}
	req := ChatCompletionRequest{
		Model:    "author/model",
		Messages: msgs,
		Extra:    map[string]any{"transforms": []any{"middle-out"}},
	}
	// ContextLength 120, max_tokens 20 → budget 100; ~204 words overflows.
	mt := 20
	req.MaxTokens = &mt
	out := applyTransforms(req, smallCtxCandidates(120))

	if got := estimateMessagesTokens(out.Messages); got > 100 {
		t.Fatalf("compressed estimate = %d, want <= budget 100", got)
	}
	if !hasMarker(out.Messages, "SYS") {
		t.Fatal("system prompt was dropped; middle-out must preserve it")
	}
	if !hasMarker(out.Messages, markerFor(0)) {
		t.Fatal("head turn was dropped; middle-out must keep the head")
	}
	if !hasMarker(out.Messages, markerFor(9)) {
		t.Fatal("tail turn was dropped; middle-out must keep the tail")
	}
	// At least one middle turn must be gone (that is the whole point).
	middleGone := false
	for i := 3; i <= 6; i++ {
		if !hasMarker(out.Messages, markerFor(i)) {
			middleGone = true
			break
		}
	}
	if !middleGone {
		t.Fatalf("no middle turn was dropped; messages=%d", len(out.Messages))
	}
	if len(out.Messages) >= len(msgs) {
		t.Fatalf("no message dropped: got %d, started with %d", len(out.Messages), len(msgs))
	}
}

func markerFor(i int) string { return "MSG" + string(rune('0'+i)) }

// TestMiddleOut_NoOpWhenFits: a request that already fits the context is returned UNCHANGED even
// with middle-out requested (compression only acts on overflow).
func TestMiddleOut_NoOpWhenFits(t *testing.T) {
	msgs := []ChatMessage{mkMsg("system", "SYS", 3), mkMsg("user", "Q", 5)}
	req := ChatCompletionRequest{Model: "a/m", Messages: msgs, Extra: map[string]any{"transforms": []any{"middle-out"}}}
	out := applyTransforms(req, smallCtxCandidates(8192))
	if len(out.Messages) != len(msgs) {
		t.Fatalf("fitting request was modified: got %d messages, want %d", len(out.Messages), len(msgs))
	}
}

// TestMiddleOut_NoOpWithoutTransform: without the transform directive, an overflowing request is
// left ALONE (freerouter never silently truncates unless asked).
func TestMiddleOut_NoOpWithoutTransform(t *testing.T) {
	msgs := []ChatMessage{mkMsg("system", "SYS", 4)}
	for i := 0; i < 10; i++ {
		msgs = append(msgs, mkMsg("user", markerFor(i), 20))
	}
	req := ChatCompletionRequest{Model: "a/m", Messages: msgs} // no transforms
	out := applyTransforms(req, smallCtxCandidates(100))
	if len(out.Messages) != len(msgs) {
		t.Fatalf("request without middle-out was modified: got %d, want %d", len(out.Messages), len(msgs))
	}
}

// TestRequestsMiddleOut_BothForms: the legacy transforms array AND the current context-
// compression plugin both enable middle-out; an unrelated request does not.
func TestRequestsMiddleOut_BothForms(t *testing.T) {
	legacy := ChatCompletionRequest{Extra: map[string]any{"transforms": []any{"middle-out"}}}
	plugin := ChatCompletionRequest{Extra: map[string]any{"plugins": []any{map[string]any{"id": "context-compression", "engine": "middle-out"}}}}
	pluginDefault := ChatCompletionRequest{Extra: map[string]any{"plugins": []any{map[string]any{"id": "context-compression"}}}}
	disabled := ChatCompletionRequest{Extra: map[string]any{"plugins": []any{map[string]any{"id": "context-compression", "enabled": false}}}}
	none := ChatCompletionRequest{Extra: map[string]any{"plugins": []any{map[string]any{"id": "web"}}}}

	if !requestsMiddleOut(legacy) {
		t.Error("legacy transforms:[middle-out] not recognized")
	}
	if !requestsMiddleOut(plugin) {
		t.Error("context-compression plugin (engine middle-out) not recognized")
	}
	if !requestsMiddleOut(pluginDefault) {
		t.Error("context-compression plugin (default engine) not recognized")
	}
	if requestsMiddleOut(disabled) {
		t.Error("explicitly disabled context-compression should NOT trigger")
	}
	if requestsMiddleOut(none) {
		t.Error("a web plugin is not a compression directive")
	}
}

// TestWebSearchRequested_OnlineAndPlugin: `:online` variant and plugins:[{id:web}] both enable
// web search; a disabled web plugin and an unrelated request do not.
func TestWebSearchRequested_OnlineAndPlugin(t *testing.T) {
	online := ChatCompletionRequest{Model: "author/model:online"}
	if _, ok := webSearchRequested(online); !ok {
		t.Error(":online variant not recognized as web search")
	}
	plug := ChatCompletionRequest{Model: "author/model", Extra: map[string]any{"plugins": []any{map[string]any{"id": "web", "max_results": float64(5)}}}}
	p, ok := webSearchRequested(plug)
	if !ok {
		t.Fatal("web plugin not recognized")
	}
	q := buildWebSearchQuery(plug, p)
	if q.MaxResults != 5 {
		t.Errorf("max_results = %d, want 5 (from the plugin config)", q.MaxResults)
	}
	disabled := ChatCompletionRequest{Model: "author/model", Extra: map[string]any{"plugins": []any{map[string]any{"id": "web", "enabled": false}}}}
	if _, ok := webSearchRequested(disabled); ok {
		t.Error("disabled web plugin should not enable web search")
	}
	plain := ChatCompletionRequest{Model: "author/model"}
	if _, ok := webSearchRequested(plain); ok {
		t.Error("plain request should not enable web search")
	}
}

// TestValidateMultimodal: a well-formed image part (data: or https url) passes; an image_url part
// missing the url is rejected; a non-image part array and a scalar string pass untouched.
func TestValidateMultimodal(t *testing.T) {
	dataURI := ChatMessage{Role: "user", Content: rawJSON(`[{"type":"text","text":"hi"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]`)}
	httpsURL := ChatMessage{Role: "user", Content: rawJSON(`[{"type":"image_url","image_url":{"url":"https://x/y.png"}}]`)}
	scalar := ChatMessage{Role: "user", Content: TextContent("plain text")}
	fileP := ChatMessage{Role: "user", Content: rawJSON(`[{"type":"file","file":{"file_data":"data:application/pdf;base64,AAAA","filename":"d.pdf"}}]`)}
	if err := validateMultimodal([]ChatMessage{dataURI, httpsURL, scalar, fileP}); err != nil {
		t.Fatalf("well-formed multimodal rejected: %v", err)
	}
	if !hasImageContent([]ChatMessage{dataURI}) {
		t.Error("hasImageContent missed a real image part")
	}
	bad := ChatMessage{Role: "user", Content: rawJSON(`[{"type":"image_url","image_url":{}}]`)}
	if err := validateMultimodal([]ChatMessage{bad}); err == nil {
		t.Error("image_url part missing url was NOT rejected")
	}
	bad2 := ChatMessage{Role: "user", Content: rawJSON(`[{"type":"image_url"}]`)}
	if err := validateMultimodal([]ChatMessage{bad2}); err == nil {
		t.Error("image_url part with no image_url object was NOT rejected")
	}
}
