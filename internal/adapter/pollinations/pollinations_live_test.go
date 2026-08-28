//go:build livevendor

// This is the REAL EXTERNAL-VENDOR probe for the reference adapter (freerouter-4c2).
// It performs a genuine chat round-trip and catalog discovery against the LIVE
// Pollinations text API (https://text.pollinations.ai) — nothing mocked, a real key-
// less OpenAI-compatible vendor on the public internet.
//
// It is GATED behind the `livevendor` build tag and is deliberately NOT part of the
// default `go test ./...` gate: that free anonymous tier is intermittently down, and a
// flaky third party must never gate CI (a flaky test is a broken test — CLAUDE.md rule
// 8). The always-green ground-source proof lives in pollinations_test.go, which drives
// this same adapter code over a real local loopback socket.
//
// Run it explicitly to verify the adapter still speaks the live vendor's real wire:
//
//	go test -tags livevendor -run Live ./internal/adapter/pollinations/...
//
// BOUNDARY (unchanged live): the adapter meters nothing. It relays the vendor's token
// envelope and injects no cost/is_byok; this test asserts that against the real vendor.
package pollinations

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// TestLive_ChatRoundTrip performs a real non-streaming chat round-trip against the live
// vendor and asserts an OpenAI-compatible response with no metering fields.
func TestLive_ChatRoundTrip(t *testing.T) {
	a := New()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	resp, err := a.Chat(ctx, adapter.ChatRequest{
		Model:    "openai-fast",
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("Reply with exactly the word: pong")}},
	})
	if err != nil {
		t.Fatalf("live chat round-trip failed (vendor may be down; this probe is not a CI gate): %v", err)
	}
	if resp.Object != "chat.completion" {
		t.Errorf("object = %q, want chat.completion", resp.Object)
	}
	if len(resp.Choices) == 0 || strings.TrimSpace(string(resp.Choices[0].Message.Content)) == "" {
		t.Fatalf("no assistant content returned from live vendor: %+v", resp.Choices)
	}
	// Boundary: the adapter must not have injected cost/is_byok into the response.
	raw, _ := json.Marshal(resp)
	for _, forbidden := range []string{`"cost"`, `"is_byok"`} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("live adapter response contains %s — metering leaked into the adapter", forbidden)
		}
	}
	t.Logf("LIVE completion: model=%s content=%q finish=%s", resp.Model,
		string(resp.Choices[0].Message.Content), resp.Choices[0].FinishReason)
}

// TestLive_ChatStream performs a real streaming round-trip against the live vendor.
func TestLive_ChatStream(t *testing.T) {
	a := New()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	var chunks int
	var content strings.Builder
	err := a.ChatStream(ctx, adapter.ChatRequest{
		Model:    "openai-fast",
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("Say hello in three words.")}},
	}, func(c adapter.ChatChunk) error {
		chunks++
		for _, ch := range c.Choices {
			content.WriteString(ch.Delta.Content)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("live streaming round-trip failed (vendor may be down; not a CI gate): %v", err)
	}
	if chunks == 0 {
		t.Fatal("live stream produced no chat.completion.chunk events")
	}
	t.Logf("LIVE streamed %d chunks; content=%q", chunks, content.String())
}

// TestLive_ModelsDiscovery discovers the live vendor catalog and asserts it normalizes
// to the oracle GET /models model shape (§1.3) with author/slug ids and USD-string price.
func TestLive_ModelsDiscovery(t *testing.T) {
	a := New()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	models, err := a.Models(ctx)
	if err != nil {
		t.Fatalf("live model discovery failed (vendor may be down; not a CI gate): %v", err)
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
