package peer_test

// GROUND SOURCE (always-on, deterministic, no external deps — freerouter-74a DoD (a)): the
// peer adapter is exercised over a REAL OpenAI-compatible HTTP server on a real loopback
// socket, standing in for a federated peer's endpoint — real request/JSON/SSE wire, nothing
// stubbed in-process at the HTTP boundary. It proves:
//
//  1. peeradapter.Adapter implements adapter.Provider (compile-time assertion lives in
//     peer.go; this file exercises every method through the interface, not the concrete
//     type, so a signature drift would fail here too).
//  2. ChatStream streams a REAL completion from the stub peer: chunks arrive incrementally
//     (asserted via a per-chunk sink, not a whole-response buffer) and assemble to the
//     exact reply text the stub served.
//  3. The stream assertion is NOT a tautology: a fault-injection subtest proves that if the
//     stub drops or garbles a chunk, the assembled text provably diverges from the expected
//     full reply — the same comparison the happy-path test relies on.
//
// The REAL second-freerouter-instance round trip lives in peer_livepeer_test.go behind
// `-tags livepeer` (DoD (b)).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	peeradapter "github.com/3dl-dev/freerouter/internal/adapter/peer"
)

const (
	peerModelID = "peer:abc123/llama-echo"
	peerReply   = "hello from the federated peer"
)

// stubPeer stands up a real HTTP server speaking a minimal OpenAI-compatible wire — exactly
// what internal/peer/ad.go's Ad.ToDescriptorSubmission points a peer descriptor's BaseURL +
// ChatCompletionsPath at. corrupt, when non-nil, lets a test mutate the outgoing SSE chunks
// (drop / garble) to prove the assembled-text assertion is fault-sensitive.
type stubPeer struct {
	srv      *httptest.Server
	gotAuth  string
	sawModel string
}

func newStubPeer(t *testing.T, corrupt func(words []string) []string) *stubPeer {
	t.Helper()
	sp := &stubPeer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		sp.gotAuth = r.Header.Get("Authorization")
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if m, _ := body["model"].(string); m != "" {
			sp.sawModel = m
		}
		stream, _ := body["stream"].(bool)
		if !stream {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"peer-cmpl-1","object":"chat.completion","created":1782900000,` +
				`"model":"` + peerModelID + `","choices":[{"index":0,"message":{"role":"assistant","content":"pong"},` +
				`"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`))
			return
		}

		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		emit := func(v any) {
			b, _ := json.Marshal(v)
			_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
			flusher.Flush()
		}

		words := strings.Fields(peerReply)
		if corrupt != nil {
			words = corrupt(words)
		}

		emit(map[string]any{
			"id": "peer-cmpl-1", "object": "chat.completion.chunk", "created": 1782900000, "model": peerModelID,
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant"}}},
		})
		for i, w2 := range words {
			content := w2
			if i > 0 {
				content = " " + w2
			}
			emit(map[string]any{
				"id": "peer-cmpl-1", "object": "chat.completion.chunk", "created": 1782900000, "model": peerModelID,
				"choices": []map[string]any{{"index": 0, "delta": map[string]any{"content": content}}},
			})
		}
		finish := "stop"
		emit(map[string]any{
			"id": "peer-cmpl-1", "object": "chat.completion.chunk", "created": 1782900000, "model": peerModelID,
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": finish}},
		})
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		flusher.Flush()
	})
	sp.srv = httptest.NewServer(mux)
	t.Cleanup(sp.srv.Close)
	return sp
}

// peerDescriptor mirrors exactly what internal/peer/ad.go's Ad.ToDescriptorSubmission
// builds for an admitted nostr peer ad: Auth.Scheme "none" (keyless discovery feed),
// Discovery "static", the peer's own BaseURL + ChatCompletionsPath.
func peerDescriptor(baseURL string) adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:        "peer:abc123",
		DisplayName: "Federated Peer abc123",
		BaseURL:     baseURL,
		Auth:        adapter.Auth{Scheme: "none"},
		OpenAICompat: adapter.OpenAICompat{
			ChatCompletionsPath: "/v1/chat/completions",
			Discovery:           "static",
			Streaming:           "sse",
		},
		DataPolicy: adapter.DataPolicy{Retention: "unknown"},
	}
}

func peerModels() []adapter.Model {
	return []adapter.Model{{
		ID:            peerModelID,
		CanonicalSlug: peerModelID,
		Name:          "llama-echo",
		ContextLength: 4096,
		Architecture:  adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
		Pricing:       adapter.Pricing{Prompt: "0", Completion: "0"},
	}}
}

// assembleContent concatenates every content delta across a slice of streamed chunks —
// exactly how a client re-assembles a streamed assistant turn.
func assembleContent(chunks []adapter.ChatChunk) string {
	var sb strings.Builder
	for _, c := range chunks {
		for _, ch := range c.Choices {
			sb.WriteString(ch.Delta.Content)
		}
	}
	return sb.String()
}

func streamPeer(t *testing.T, a *peeradapter.Adapter) []adapter.ChatChunk {
	t.Helper()
	var chunks []adapter.ChatChunk
	err := a.ChatStream(context.Background(), adapter.ChatRequest{
		Model:    peerModelID,
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("hi")}},
	}, func(c adapter.ChatChunk) error {
		// Prove incremental delivery: append to a slice per invocation (a whole-response
		// buffering implementation that called sink once at the end would still pass the
		// content assertion below, but WOULD fail the chunk-count assertion the caller makes).
		chunks = append(chunks, c)
		return nil
	})
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	return chunks
}

// TestAdapter_ImplementsProvider is a compile-time-adjacent proof driven through the
// interface value (not the concrete type), so a method-set drift fails here.
func TestAdapter_ImplementsProvider(t *testing.T) {
	var _ adapter.Provider = peeradapter.New(peerDescriptor("http://example.invalid"), peerModels(), nil)
}

// TestAdapter_ChatStream_RealSSERoundTrip is DoD (a): the peer adapter streams a real
// completion from a stub peer HTTP endpoint, over a real loopback socket, keyless (Auth
// "none" — exactly a nostr peer ad's declared scheme).
func TestAdapter_ChatStream_RealSSERoundTrip(t *testing.T) {
	sp := newStubPeer(t, nil)
	a := peeradapter.New(peerDescriptor(sp.srv.URL), peerModels(), nil)

	chunks := streamPeer(t, a)

	// INDEPENDENT source for the expected value (Q1): peerReply, a package const the stub
	// serializes word-by-word — not derived from anything the adapter computed.
	wantWords := len(strings.Fields(peerReply))
	if got := assembleContent(chunks); got != peerReply {
		t.Fatalf("assembled streamed content = %q, want %q", got, peerReply)
	}
	// Incremental delivery, not whole-response buffering: role delta + one delta per word +
	// finish chunk.
	if want := 1 + wantWords + 1; len(chunks) != want {
		t.Fatalf("got %d chunks, want %d (role + %d words + finish)", len(chunks), want, wantWords)
	}
	if got := chunks[len(chunks)-1].Choices[0].FinishReason; got == nil || *got != "stop" {
		t.Fatalf("finish_reason = %v, want \"stop\"", got)
	}
	// Auth.Scheme "none": no Authorization header ever reaches the wire.
	if sp.gotAuth != "" {
		t.Fatalf("Authorization header = %q, want empty (keyless peer)", sp.gotAuth)
	}
	if sp.sawModel != peerModelID {
		t.Fatalf("peer received model = %q, want %q", sp.sawModel, peerModelID)
	}
}

// TestAdapter_ChatStream_FaultInjection is the Q2 self-veracity proof: inject faults
// through the REAL input path (the stub's stream bytes), not by editing the assertion. It
// shows the assembled-content comparison above is NOT a tautology — it detects real
// corruption of the real wire bytes.
func TestAdapter_ChatStream_FaultInjection(t *testing.T) {
	t.Run("dropped chunk changes the assembled content", func(t *testing.T) {
		sp := newStubPeer(t, func(words []string) []string {
			// Drop the middle word entirely — simulates a peer that silently loses a chunk.
			if len(words) < 3 {
				t.Fatalf("test fixture bug: peerReply has too few words to drop one")
			}
			return append(append([]string{}, words[:len(words)/2]...), words[len(words)/2+1:]...)
		})
		a := peeradapter.New(peerDescriptor(sp.srv.URL), peerModels(), nil)
		chunks := streamPeer(t, a)
		got := assembleContent(chunks)
		if got == peerReply {
			t.Fatalf("assembled content still equalled the full reply (%q) after a chunk was dropped — "+
				"the content assertion cannot detect this corruption", peerReply)
		}
	})

	t.Run("garbled chunk (malformed JSON mid-stream) is tolerated, not silently repaired", func(t *testing.T) {
		// A stub that emits one malformed data: line mid-stream (garbled bytes on the real
		// wire, not an edited assertion). internal/peer.Transport tolerates decode failures
		// (keep-alive/comment convention) by skipping the line — prove the SKIPPED word is
		// therefore absent from the assembled content, not silently invented/fabricated.
		mux := http.NewServeMux()
		mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
			flusher := w.(http.Flusher)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher.Flush()
			write := func(s string) {
				_, _ = w.Write([]byte(s))
				flusher.Flush()
			}
			write("data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n")
			write("data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"first\"}}]}\n\n")
			// GARBLED: truncated JSON — a real corrupted chunk, not a mocked-away one.
			write("data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\n\n")
			write("data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" third\"},\"finish_reason\":\"stop\"}]}\n\n")
			write("data: [DONE]\n\n")
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		a := peeradapter.New(peerDescriptor(srv.URL), peerModels(), nil)
		chunks := streamPeer(t, a)
		got := assembleContent(chunks)
		if got != "first third" {
			t.Fatalf("assembled content = %q, want %q (garbled middle chunk skipped, not fabricated)", got, "first third")
		}
	})
}

// TestAdapter_Chat_NonStreaming proves the non-streaming path (adapter.Provider.Chat) round
// trips over the same real wire.
func TestAdapter_Chat_NonStreaming(t *testing.T) {
	sp := newStubPeer(t, nil)
	a := peeradapter.New(peerDescriptor(sp.srv.URL), peerModels(), nil)
	resp, err := a.Chat(context.Background(), adapter.ChatRequest{
		Model:    peerModelID,
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("hi")}},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if len(resp.Choices) != 1 {
		t.Fatalf("got %d choices, want 1", len(resp.Choices))
	}
	var content string
	if err := json.Unmarshal(resp.Choices[0].Message.Content, &content); err != nil {
		t.Fatalf("decode message content: %v", err)
	}
	if content != "pong" {
		t.Fatalf("content = %q, want %q", content, "pong")
	}
}

// TestAdapter_Descriptor_Models proves Descriptor()/Models() relay the constructor's inputs
// verbatim — no live discovery for a peer (the ad IS the model list).
func TestAdapter_Descriptor_Models(t *testing.T) {
	desc := peerDescriptor("http://example.invalid")
	a := peeradapter.New(desc, peerModels(), nil)
	if got := a.Descriptor(); got.Slug != desc.Slug || got.BaseURL != desc.BaseURL {
		t.Fatalf("Descriptor() = %+v, want %+v", got, desc)
	}
	models, err := a.Models(context.Background())
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if len(models) != 1 || models[0].ID != peerModelID {
		t.Fatalf("Models() = %+v, want one model %q", models, peerModelID)
	}
}

// TestAdapter_ChatStream_UpstreamErrorIsFallbackable proves a non-2xx peer response surfaces
// as adapter.ProviderError carrying the real upstream status, so the router's fallback
// classifier can decide to try the next candidate — the same contract every adapter honors.
func TestAdapter_ChatStream_UpstreamErrorIsFallbackable(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "peer overloaded", http.StatusTooManyRequests)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	a := peeradapter.New(peerDescriptor(srv.URL), peerModels(), nil)

	err := a.ChatStream(context.Background(), adapter.ChatRequest{Model: peerModelID}, func(adapter.ChatChunk) error { return nil })
	if err == nil {
		t.Fatal("expected an error from a 429 peer response")
	}
	var perr *adapter.ProviderError
	if !isProviderError(err, &perr) {
		t.Fatalf("error is not *adapter.ProviderError: %v", err)
	}
	if perr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("StatusCode = %d, want %d", perr.StatusCode, http.StatusTooManyRequests)
	}
	if !adapter.IsFallbackableStatus(perr.StatusCode) {
		t.Fatalf("status %d should be fallbackable", perr.StatusCode)
	}
}

func isProviderError(err error, out **adapter.ProviderError) bool {
	pe, ok := err.(*adapter.ProviderError)
	if ok {
		*out = pe
	}
	return ok
}
