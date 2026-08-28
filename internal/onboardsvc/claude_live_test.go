//go:build liveclaude

package onboardsvc_test

// LIVE probe of the REAL Claude descriptor generation (docs/design/two-sided-supply.md §2.1).
// Gated behind -tags liveclaude AND the presence of ANTHROPIC_API_KEY, so the always-green
// suite (service_test.go) never depends on a network call or a key. Run with:
//
//	ANTHROPIC_API_KEY=... go test -tags liveclaude ./internal/onboardsvc/
//
// It proves the single structured-output call with web_fetch on a real provider's docs URL
// emits a descriptor that passes the STRUCTURAL validator (the same Validate the gate runs
// first). It does NOT run the live probe / seam proof — that needs a real provider credential
// and would spend real money — so this is exactly "the real-Claude generation is a gated live
// probe" per the DoD.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/onboarding"
	"github.com/3dl-dev/freerouter/internal/onboardsvc"
)

func TestClaudeGenerator_LiveGeneratesValidDescriptor(t *testing.T) {
	key := os.Getenv("ANTHROPIC_API_KEY")
	if key == "" {
		t.Skip("SKIP (loud): ANTHROPIC_API_KEY unset — the live Claude generation probe requires a real key")
	}

	gen := onboardsvc.NewClaudeGenerator(key)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// Groq is a documented OpenAI-compatible vendor with a standard /models list.
	onb, err := gen.Generate(ctx, onboardsvc.GenerateInput{
		DocsURL:   "https://console.groq.com/docs/openai",
		BaseURL:   "https://api.groq.com/openai/v1",
		Scheme:    "bearer",
		KeyEnv:    "GROQ_API_KEY",
		Streaming: "sse",
	})
	if err != nil {
		t.Fatalf("live Claude generation failed: %v", err)
	}

	// The generated descriptor must pass the SAME structural validator the go-live gate runs.
	if err := onboarding.Validate(onb); err != nil {
		t.Fatalf("live-generated descriptor failed Validate: %v\n%+v", err, onb.Provider)
	}
	if onb.Provider.BaseURL == "" || onb.Provider.Slug == "" {
		t.Fatalf("live-generated descriptor missing slug/base_url: %+v", onb.Provider)
	}
	t.Logf("live Claude generated descriptor: slug=%q base_url=%q discovery=%q models=%d",
		onb.Provider.Slug, onb.Provider.BaseURL, onb.Provider.OpenAICompat.Discovery, len(onb.Models))
}
