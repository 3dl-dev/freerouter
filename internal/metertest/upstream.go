package metertest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"

	"github.com/3dl-dev/freerouter/internal/core"
)

// Upstream is a mock OpenAI-compatible provider (an httptest.Server) that the
// fixture points freerouter's egress at, so no external provider, network, or
// secret is needed. It speaks the OpenAI Chat Completions wire shape (mirrored by
// internal/core) and returns a deterministic usage block the metering seam settles
// against — the token counts a real provider would report, sourced here from the
// provider result rather than invented at the meter boundary.
//
// It also records the Authorization header it received, so a test can prove the
// operator credential materialized at egress (the seam's Credential call) and rode
// out to the provider — never to a tenant-facing surface.
type Upstream struct {
	server *httptest.Server

	// PromptTokens / CompletionTokens are the usage the upstream reports for every
	// completion (defaults 1000 / 500). Set before driving a metered chat to make
	// the settled cost deterministic.
	PromptTokens     int
	CompletionTokens int
	// CachedTokens / CacheWriteTokens, when > 0, make the upstream report prompt-caching
	// activity via usage.prompt_tokens_details (the OpenAI/DeepInfra/OpenRouter dialect),
	// exactly as a real caching provider does. PromptTokens stays INCLUSIVE of CachedTokens
	// (the OpenAI convention). Default 0 = no cache reporting (envelope unchanged). Epic #4.
	CachedTokens     int
	CacheWriteTokens int
	// Reply is the assistant content returned (default a fixed string).
	Reply string
	// ToolCallDeltas, when non-empty, makes the STREAMING path emit a STREAMED assistant
	// tool-call turn instead of content words: after the opening role delta, one SSE chunk
	// per entry carrying that entry verbatim as `delta.tool_calls` (an array-of-partials the
	// client re-assembles), then a finish chunk with finish_reason "tool_calls". Each entry
	// is a raw JSON tool_calls array fragment exactly as a real provider streams it. Default
	// empty = content-word streaming (unchanged). Ignored by the non-streaming path.
	ToolCallDeltas []json.RawMessage
	// HoldFinal, when non-nil, blocks the streaming handler right before it emits its
	// TERMINAL usage chunk (and [DONE]) until the channel is closed/received. It lets a
	// test drive the incremental-streaming proof (C-16): the client can be shown to have
	// received a `data:` byte BEFORE the upstream is allowed to send its final chunk, so
	// a whole-response-buffering relay would deadlock instead of pass. Default nil =
	// current behavior (no hold); the non-streaming path ignores it.
	HoldFinal chan struct{}

	mu       sync.Mutex
	calls    int
	lastAuth string
	lastReq  core.ChatCompletionRequest
}

// NewUpstream starts a mock provider server with deterministic defaults. Call
// Close (or use the fixture, which registers cleanup) to shut it down.
func NewUpstream() *Upstream {
	u := &Upstream{
		PromptTokens:     1000,
		CompletionTokens: 500,
		Reply:            "mock upstream completion",
	}
	u.server = httptest.NewServer(http.HandlerFunc(u.handle))
	return u
}

func (u *Upstream) handle(w http.ResponseWriter, r *http.Request) {
	var req core.ChatCompletionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	u.mu.Lock()
	u.calls++
	u.lastAuth = r.Header.Get("Authorization")
	u.lastReq = req
	pt, ct, reply := u.PromptTokens, u.CompletionTokens, u.Reply
	cachedRead, cacheWrite := u.CachedTokens, u.CacheWriteTokens
	toolCalls := u.ToolCallDeltas
	u.mu.Unlock()

	if req.Stream {
		u.handleStream(w, req, pt, ct, reply, toolCalls, cachedRead, cacheWrite)
		return
	}

	resp := upstreamResponse{
		ID:      "upstream-cmpl",
		Object:  "chat.completion",
		Created: 0,
		Model:   req.Model,
		Choices: []core.ChatCompletionChoice{{
			Index:        0,
			Message:      core.ChatMessage{Role: "assistant", Content: core.TextContent(reply)},
			FinishReason: "stop",
		}},
		Usage: upstreamUsageEnvelope(pt, ct, cachedRead, cacheWrite),
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// upstreamResponse mirrors core.ChatCompletionResponse but carries the wire-level usage
// envelope (upstreamUsage) so the mock can report OpenAI-style prompt_tokens_details — a shape
// core.Usage does not model. It is what a real caching provider returns on the wire.
type upstreamResponse struct {
	ID      string                      `json:"id"`
	Object  string                      `json:"object"`
	Created int64                       `json:"created"`
	Model   string                      `json:"model"`
	Choices []core.ChatCompletionChoice `json:"choices"`
	Usage   upstreamUsage               `json:"usage"`
}

// upstreamUsage is the OpenAI token envelope as a caching provider reports it on the wire,
// with the optional prompt_tokens_details cache breakdown.
type upstreamUsage struct {
	PromptTokens        int                    `json:"prompt_tokens"`
	CompletionTokens    int                    `json:"completion_tokens"`
	TotalTokens         int                    `json:"total_tokens"`
	PromptTokensDetails *upstreamPromptDetails `json:"prompt_tokens_details,omitempty"`
}

type upstreamPromptDetails struct {
	CachedTokens     int `json:"cached_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
}

// upstreamUsageEnvelope builds the wire usage envelope, attaching prompt_tokens_details only
// when the mock is configured to report cache activity.
func upstreamUsageEnvelope(pt, ct, cachedRead, cacheWrite int) upstreamUsage {
	u := upstreamUsage{PromptTokens: pt, CompletionTokens: ct, TotalTokens: pt + ct}
	if cachedRead > 0 || cacheWrite > 0 {
		u.PromptTokensDetails = &upstreamPromptDetails{CachedTokens: cachedRead, CacheWriteTokens: cacheWrite}
	}
	return u
}

// upstreamChunk is the OpenAI streaming chunk the mock provider emits (object
// "chat.completion.chunk"). The terminal chunk carries the token-usage envelope the way a
// real vendor does with stream_options.include_usage — no cost/is_byok (that is the meter's).
type upstreamChunk struct {
	ID      string                `json:"id"`
	Object  string                `json:"object"`
	Created int64                 `json:"created"`
	Model   string                `json:"model"`
	Choices []upstreamChunkChoice `json:"choices"`
	Usage   *upstreamUsage        `json:"usage,omitempty"`
}

type upstreamChunkChoice struct {
	Index        int            `json:"index"`
	Delta        core.ChatDelta `json:"delta"`
	FinishReason *string        `json:"finish_reason"`
}

// handleStream serves the completion as OpenAI-compatible SSE: an opening role delta, one
// content delta per whitespace-delimited word, a finish chunk, then a terminal usage chunk
// carrying the token counts, then the [DONE] sentinel — flushing per event so the router's
// relay is exercised as a genuine incremental stream.
func (u *Upstream) handleStream(w http.ResponseWriter, req core.ChatCompletionRequest, pt, ct int, reply string, toolCalls []json.RawMessage, cachedRead, cacheWrite int) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	emit := func(c upstreamChunk) {
		b, _ := json.Marshal(c)
		_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
		flusher.Flush()
	}
	base := func() upstreamChunk {
		return upstreamChunk{ID: "upstream-cmpl", Object: "chat.completion.chunk", Model: req.Model}
	}

	role := base()
	role.Choices = []upstreamChunkChoice{{Index: 0, Delta: core.ChatDelta{Role: "assistant"}}}
	emit(role)

	finishReason := "stop"
	if len(toolCalls) > 0 {
		// A STREAMED assistant tool-call turn: one chunk per tool_calls array-of-partials
		// fragment, verbatim, exactly as a real provider streams them for client re-assembly.
		for _, frag := range toolCalls {
			c := base()
			c.Choices = []upstreamChunkChoice{{Index: 0, Delta: core.ChatDelta{ToolCalls: frag}}}
			emit(c)
		}
		finishReason = "tool_calls"
	} else {
		for i, word := range strings.Fields(reply) {
			content := word
			if i > 0 {
				content = " " + word
			}
			c := base()
			c.Choices = []upstreamChunkChoice{{Index: 0, Delta: core.ChatDelta{Content: content}}}
			emit(c)
		}
	}

	fin := base()
	fin.Choices = []upstreamChunkChoice{{Index: 0, Delta: core.ChatDelta{}, FinishReason: &finishReason}}
	emit(fin)

	// C-16 sync point: block the terminal chunk until the test releases it, so the test
	// can prove the client already received an earlier `data:` byte (incremental relay).
	if u.HoldFinal != nil {
		<-u.HoldFinal
	}

	// Terminal usage chunk (include_usage semantics): token counts + optional cache split.
	usage := base()
	usage.Choices = []upstreamChunkChoice{}
	env := upstreamUsageEnvelope(pt, ct, cachedRead, cacheWrite)
	usage.Usage = &env
	emit(usage)

	_, _ = w.Write([]byte("data: [DONE]\n\n"))
	flusher.Flush()
}

// URL is the base URL of the mock provider (an OpenAI-compatible chat endpoint).
func (u *Upstream) URL() string { return u.server.URL }

// Close shuts the mock provider down.
func (u *Upstream) Close() { u.server.Close() }

// Calls returns how many completions the mock provider has served.
func (u *Upstream) Calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls
}

// LastAuthorization returns the Authorization header of the most recent call —
// used to assert the operator credential materialized at egress.
func (u *Upstream) LastAuthorization() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.lastAuth
}

// LastRequest returns the decoded request body of the most recent call — used to assert the
// full request (including the message long tail: tool_calls, name/tool_call_id, multipart
// content, per-message Extra) arrived at the provider intact (freerouter-be7).
func (u *Upstream) LastRequest() core.ChatCompletionRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.lastReq
}
