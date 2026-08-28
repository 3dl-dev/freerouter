//go:build livevendor

// This is the REAL EXTERNAL-VENDOR probe for the emitted Together adapter (OpenRouter-parity
// epic #2). It performs a genuine chat round-trip against the LIVE Together AI API
// (https://api.together.ai/v1) — nothing mocked, a real BEARER-keyed OpenAI-compatible vendor.
//
// It is GATED behind the `livevendor` build tag and is deliberately NOT part of the default
// `go test ./...` gate: it needs a real key and a live third party, and a flaky/keyed
// dependency must never gate CI (CLAUDE.md rule 8). The always-green ground-source proof lives
// in together_test.go, which drives this same adapter code over a real local loopback socket.
// This probe SKIPS when TOGETHER_API_KEY is unset.
//
// Run it explicitly:
//
//	TOGETHER_API_KEY=... go test -tags livevendor -run Live ./internal/adapter/together/...
//
// BOUNDARY (unchanged live): the adapter meters nothing. It relays the vendor's token envelope
// and injects no cost/is_byok; this test asserts that against the real vendor. The key is
// injected through the seam credential (adapter.WithProviderCredential), exactly as the router
// will inject the meter-resolved secret at egress.
package together

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

func TestLive_ChatRoundTrip(t *testing.T) {
	key := strings.TrimSpace(os.Getenv(KeyEnv))
	if key == "" {
		t.Skipf("%s unset — live probe skipped (not a CI gate)", KeyEnv)
	}
	a := New()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	resp, err := a.Chat(adapter.WithProviderCredential(ctx, key), adapter.ChatRequest{
		Model:    "meta-llama/Llama-3.3-70B-Instruct-Turbo",
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("Reply with exactly the word: pong")}},
	})
	if err != nil {
		t.Fatalf("live chat round-trip failed (vendor may be down; not a CI gate): %v", err)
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
