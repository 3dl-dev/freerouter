//go:build livevendor

// REAL EXTERNAL-VENDOR probe for the emitted Fireworks adapter (OpenRouter-parity epic #2).
// A genuine chat round-trip against the LIVE Fireworks API (https://api.fireworks.ai/inference/v1).
// GATED behind `livevendor` and NOT part of the default gate (needs a real key + a live third
// party; CLAUDE.md rule 8). SKIPS when FIREWORKS_API_KEY is unset.
//
//	FIREWORKS_API_KEY=... go test -tags livevendor -run Live ./internal/adapter/fireworks/...
package fireworks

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
		Model:    "accounts/fireworks/models/llama-v3p3-70b-instruct",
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
			t.Errorf("live adapter response contains %s — metering leaked", forbidden)
		}
	}
	t.Logf("LIVE completion: model=%s content=%q", resp.Model, string(resp.Choices[0].Message.Content))
}
