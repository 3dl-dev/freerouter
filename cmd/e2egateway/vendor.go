package main

// vendor.go stands up a LOCAL MOCK of the skill-onboarded Groq vendor's OpenAI-compatible
// wire, so the browser e2e (freerouter-569) can stream a metered completion end-to-end with
// NO external provider, network, or secret. It is the VENDOR side of the boundary only — the
// upstream a real Groq would be. Nothing here is the meter: the mock reports token counts a
// real vendor would, and the in-repo metering library's meter (seedMeter) prices/reserves/
// settles/records them un-bypassably (see main.go). The mock never sees a tenant, wallet, or cost.
//
// It faithfully speaks Groq's real shape (captured as descriptor DATA by the onboard-vendor
// skill, exercised in internal/adapter/groq): the OpenAI "list" /models discovery with the
// context_window extension, and the standard /chat/completions path with SSE streaming that
// carries a TERMINAL usage chunk (stream_options.include_usage semantics) so the router can
// Settle the stream against provider-reported counts (CONTRACT-STREAM-2). It also records the
// Authorization header it last saw, proving the operator credential materialized only at
// egress and rode out to the vendor.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
)

// vendorModelID is the raw model id the mock vendor publishes at /models. The catalog indexes
// it under the groq slug, so the routable id the browser chats against is "groq/" + this.
const vendorModelID = "llama-3.3-70b-versatile"

// vendorReply is the assistant content the mock streams back, one word per SSE content chunk,
// so the browser observes a genuine token-by-token stream.
const vendorReply = "pong from the onboarded groq vendor"

// mockVendor is the loopback OpenAI-wire server an onboarded adapter egresses to. The
// pre-seeded harness uses one instance standing in for Groq; the 0.3 provider-self-onboard
// e2e stands up a SECOND instance (newMockVendorWith) standing in for the freshly
// self-listed vendor — same wire, different model id / reply / token counts, so the two
// completions are independently assertable.
type mockVendor struct {
	server *httptest.Server

	// modelID is the raw model id this mock publishes at /models and echoes in completions.
	modelID string
	// reply is the assistant content streamed/returned, one word per SSE content chunk.
	reply string

	// Token counts the vendor reports on every completion — the numbers the linked meter
	// prices and settles against. Non-zero so the settled cost is a real, assertable figure.
	promptTokens     int
	completionTokens int

	mu       sync.Mutex
	lastAuth string
	// lastChatBody is the raw JSON of the most recent /chat/completions request the router
	// forwarded to this upstream. The playground e2e (epic #7) reads it back through a
	// harness-only route to PROVE the browser sent the full conversation history (system +
	// prior turns + the new user turn) and the sampling params — i.e. the gateway relayed
	// verbatim what the UI assembled. It is inspection-only; nothing here meters or bills.
	lastChatBody []byte
}

// newMockVendor starts the mock Groq upstream on a loopback socket (the pre-seeded vendor).
func newMockVendor() *mockVendor {
	return newMockVendorWith(vendorModelID, vendorReply, 11, 7)
}

// newMockVendorWith starts a mock OpenAI-wire upstream reporting the given model id, reply,
// and token counts. It is the vendor stand-in for a vendor the provider self-onboards at
// runtime (the ONLY stand-in in that flow besides the descriptor generator).
func newMockVendorWith(modelID, reply string, promptTokens, completionTokens int) *mockVendor {
	v := &mockVendor{modelID: modelID, reply: reply, promptTokens: promptTokens, completionTokens: completionTokens}
	mux := http.NewServeMux()
	mux.HandleFunc("/models", v.handleModels)
	mux.HandleFunc("/chat/completions", v.handleChat)
	v.server = httptest.NewServer(mux)
	return v
}

func (v *mockVendor) URL() string { return v.server.URL }

func (v *mockVendor) Close() { v.server.Close() }

// handleModels serves Groq's OpenAI-list discovery envelope with the context_window +
// max_completion_tokens extensions the adapter normalizes into the oracle §1.3 model shape.
func (v *mockVendor) handleModels(w http.ResponseWriter, r *http.Request) {
	v.recordAuth(r)
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"object":"list","data":[`+
		`{"id":%q,"object":"model","created":1733447754,"owned_by":"Meta",`+
		`"active":true,"context_window":131072,"max_completion_tokens":32768}]}`, v.modelID)
}

// handleChat serves the standard OpenAI /chat/completions path — streaming (with a terminal
// usage chunk) or buffered — reporting the mock's deterministic token counts.
func (v *mockVendor) handleChat(w http.ResponseWriter, r *http.Request) {
	v.recordAuth(r)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	// Capture the exact forwarded request so the harness can inspect that the browser sent the
	// full history + params (epic #7). Then decode from the captured bytes.
	v.mu.Lock()
	v.lastChatBody = raw
	v.mu.Unlock()
	var body map[string]any
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	pt, ct := v.promptTokens, v.completionTokens
	if stream, _ := body["stream"].(bool); stream {
		v.streamChat(w, pt, ct)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"id":"chatcmpl-groq-mock","object":"chat.completion","created":1782826230,`+
		`"model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":%q},`+
		`"finish_reason":"stop"}],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d}}`,
		v.modelID, v.reply, pt, ct, pt+ct)
}

// streamChat emits a real OpenAI chat.completion.chunk SSE stream (flush-per-event): an
// opening role delta, one content delta per word, a stop finish chunk, then the TERMINAL
// usage chunk (include_usage) the router Settles against, then [DONE].
func (v *mockVendor) streamChat(w http.ResponseWriter, pt, ct int) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	fl.Flush()

	emit := func(payload string) {
		fmt.Fprintf(w, "data: %s\n\n", payload)
		fl.Flush()
	}

	emit(fmt.Sprintf(`{"id":"chatcmpl-groq-mock","object":"chat.completion.chunk","created":1782826230,"model":%q,`+
		`"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`, v.modelID))
	for i, word := range strings.Fields(v.reply) {
		content := word
		if i > 0 {
			content = " " + word
		}
		b, _ := json.Marshal(content)
		emit(fmt.Sprintf(`{"id":"chatcmpl-groq-mock","object":"chat.completion.chunk","created":1782826230,"model":%q,`+
			`"choices":[{"index":0,"delta":{"content":%s}}]}`, v.modelID, string(b)))
	}
	emit(fmt.Sprintf(`{"id":"chatcmpl-groq-mock","object":"chat.completion.chunk","created":1782826230,"model":%q,`+
		`"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, v.modelID))
	// Terminal usage chunk (stream_options.include_usage): token counts only, no cost.
	emit(fmt.Sprintf(`{"id":"chatcmpl-groq-mock","object":"chat.completion.chunk","created":1782826230,"model":%q,`+
		`"choices":[],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d}}`, v.modelID, pt, ct, pt+ct))

	fmt.Fprint(w, "data: [DONE]\n\n")
	fl.Flush()
}

// LastChat returns a copy of the most recent /chat/completions request body this upstream
// received (empty until the first chat). Harness inspection only (epic #7 playground e2e).
func (v *mockVendor) LastChat() []byte {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make([]byte, len(v.lastChatBody))
	copy(out, v.lastChatBody)
	return out
}

func (v *mockVendor) recordAuth(r *http.Request) {
	v.mu.Lock()
	v.lastAuth = r.Header.Get("Authorization")
	v.mu.Unlock()
}
