//go:build livevendor

// This is the REAL EXTERNAL-VENDOR probe for the emitted Groq adapter (freerouter-a7e).
// It performs a genuine chat round-trip and catalog discovery against the LIVE Groq API
// (https://api.groq.com/openai/v1) — nothing mocked, a real BEARER-keyed OpenAI-compatible
// vendor on the public internet.
//
// It is GATED behind the `livevendor` build tag and is deliberately NOT part of the default
// `go test ./...` gate: it needs a real key and a live third party, and a flaky/keyed
// dependency must never gate CI (a flaky test is a broken test — CLAUDE.md rule 8). The
// always-green ground-source proof lives in groq_test.go, which drives this same adapter
// code over a real local loopback socket. This probe SKIPS when GROQ_API_KEY is unset.
//
// Run it explicitly to verify the adapter still speaks Groq's real wire:
//
//	GROQ_API_KEY=... go test -tags livevendor -run Live ./internal/adapter/groq/...
//
// BOUNDARY (unchanged live): the adapter meters nothing. It relays the vendor's token
// envelope and injects no cost/is_byok; this test asserts that against the real vendor. The
// key is injected through the seam credential (adapter.WithProviderCredential), exactly as
// the router injects the meter-resolved operator secret at egress — never a field of the
// adapter.
package groq

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

const liveModel = "llama-3.3-70b-versatile"

func liveCtx(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	key := os.Getenv(KeyEnv)
	if key == "" {
		t.Skipf("%s unset — skipping live Groq probe (not a CI gate)", KeyEnv)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	return adapter.WithProviderCredential(ctx, key), cancel
}

// TestLive_ChatRoundTrip performs a real non-streaming chat round-trip against live Groq and
// asserts an OpenAI-compatible response with no metering fields.
func TestLive_ChatRoundTrip(t *testing.T) {
	ctx, cancel := liveCtx(t)
	defer cancel()
	a := New()

	resp, err := a.Chat(ctx, adapter.ChatRequest{
		Model:    liveModel,
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("Reply with exactly the word: pong")}},
	})
	if err != nil {
		t.Fatalf("live chat round-trip failed (vendor/key issue; this probe is not a CI gate): %v", err)
	}
	if resp.Object != "chat.completion" {
		t.Errorf("object = %q, want chat.completion", resp.Object)
	}
	if len(resp.Choices) == 0 || strings.TrimSpace(string(resp.Choices[0].Message.Content)) == "" {
		t.Fatalf("no assistant content returned from live vendor: %+v", resp.Choices)
	}
	raw, _ := json.Marshal(resp)
	for _, forbidden := range []string{`"cost"`, `"is_byok"`} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("live adapter response contains %s — metering leaked into the adapter", forbidden)
		}
	}
	t.Logf("LIVE completion: model=%s content=%q finish=%s", resp.Model,
		string(resp.Choices[0].Message.Content), resp.Choices[0].FinishReason)
}

// TestLive_ChatStream performs a real streaming round-trip against live Groq.
func TestLive_ChatStream(t *testing.T) {
	ctx, cancel := liveCtx(t)
	defer cancel()
	a := New()

	var chunks int
	var content strings.Builder
	err := a.ChatStream(ctx, adapter.ChatRequest{
		Model:    liveModel,
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("Say hello in three words.")}},
	}, func(c adapter.ChatChunk) error {
		chunks++
		for _, ch := range c.Choices {
			content.WriteString(ch.Delta.Content)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("live streaming round-trip failed (vendor/key issue; not a CI gate): %v", err)
	}
	if chunks == 0 {
		t.Fatal("live stream produced no chat.completion.chunk events")
	}
	t.Logf("LIVE streamed %d chunks; content=%q", chunks, content.String())
}

// TestLive_ModelsDiscovery discovers the live Groq catalog and asserts it normalizes to the
// oracle GET /models model shape (§1.3) with author/slug ids and a reported context window.
func TestLive_ModelsDiscovery(t *testing.T) {
	ctx, cancel := liveCtx(t)
	defer cancel()
	a := New()

	models, err := a.Models(ctx)
	if err != nil {
		t.Fatalf("live model discovery failed (vendor/key issue; not a CI gate): %v", err)
	}
	if len(models) == 0 {
		t.Fatal("live vendor returned no models")
	}
	for _, m := range models {
		if !strings.HasPrefix(m.ID, Slug+"/") {
			t.Errorf("live model id %q is not author/slug under %q", m.ID, Slug)
		}
		if m.ContextLength <= 0 {
			t.Errorf("live model %q missing context_length", m.ID)
		}
	}
	t.Logf("LIVE discovered %d model(s); first id=%s", len(models), models[0].ID)
}
