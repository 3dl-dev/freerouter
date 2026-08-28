//go:build livevendor

// This is the REAL EXTERNAL-VENDOR probe for the emitted DeepInfra adapter (freerouter-aa1).
// It performs a genuine chat round-trip and catalog slurp against the LIVE DeepInfra API
// (https://api.deepinfra.com/v1/openai) — nothing mocked, a real BEARER-keyed
// OpenAI-compatible vendor on the public internet.
//
// It is GATED behind the `livevendor` build tag and is deliberately NOT part of the default
// `go test ./...` gate: it needs a real key and a live third party, and a flaky/keyed
// dependency must never gate CI (a flaky test is a broken test — CLAUDE.md rule 8). The
// always-green ground-source proof lives in deepinfra_test.go, which drives this same adapter
// code over a real local loopback socket. This probe SKIPS when no key is set.
//
// The key is read from DEEPINFRA_API_KEY, falling back to FORGE_DEEPINFRA_API_KEY (the
// cutover fallback). Run it explicitly to verify the adapter still speaks DeepInfra's real
// wire:
//
//	DEEPINFRA_API_KEY=... go test -tags livevendor -run Live ./internal/adapter/deepinfra/...
//
// BOUNDARY (unchanged live): the adapter meters nothing. It relays the vendor's token
// envelope and injects no cost/is_byok; this test asserts that against the real vendor. The
// key is injected through the seam credential (adapter.WithProviderCredential), exactly as
// the router injects the meter-resolved operator secret at egress — never a field of the
// adapter.
package deepinfra

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// liveModel is a stable, widely-hosted DeepInfra model for the live probe.
const liveModel = "meta-llama/Meta-Llama-3.1-8B-Instruct"

// liveKey reads the operator key from the freerouter-native env, falling back to the
// forge-native env during cutover.
func liveKey() string {
	if k := os.Getenv(KeyEnv); k != "" {
		return k
	}
	return os.Getenv(FallbackKeyEnv)
}

func liveCtx(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	key := liveKey()
	if key == "" {
		t.Skipf("%s / %s unset — skipping live DeepInfra probe (not a CI gate)", KeyEnv, FallbackKeyEnv)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	return adapter.WithProviderCredential(ctx, key), cancel
}

// TestLive_ChatRoundTrip performs a real non-streaming chat round-trip against live DeepInfra
// and asserts an OpenAI-compatible response with no metering fields.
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

// TestLive_ChatStream performs a real streaming round-trip against live DeepInfra.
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

// TestLive_ModelsDiscovery slurps the live DeepInfra catalog and asserts it normalizes to the
// oracle GET /models model shape (§1.3) with author/slug ids and stamped USD-string pricing.
func TestLive_ModelsDiscovery(t *testing.T) {
	ctx, cancel := liveCtx(t)
	defer cancel()
	a := New()

	models, err := a.Models(ctx)
	if err != nil {
		t.Fatalf("live model slurp failed (vendor/key issue; not a CI gate): %v", err)
	}
	if len(models) == 0 {
		t.Fatal("live vendor returned no models")
	}
	for _, m := range models {
		// Catalog ids are now the SHARED canonical author/slug (no vendor prefix), so the same
		// model coalesces across vendors/peers (freerouter-45f + canonical coalescing).
		if strings.HasPrefix(m.ID, Slug+"/") || !strings.Contains(m.ID, "/") {
			t.Errorf("live model id %q is not canonical author/slug (should be un-prefixed, e.g. anthropic/claude-…)", m.ID)
		}
		if m.Pricing.Prompt == "" || m.Pricing.Prompt == "0" {
			t.Errorf("live model %q has zero/empty list price (never Free-but-charged): %+v", m.ID, m.Pricing)
		}
	}
	t.Logf("LIVE slurped %d model(s); first id=%s", len(models), models[0].ID)
}
