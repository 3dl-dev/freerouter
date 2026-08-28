//go:build livevendor

// This is the REAL EXTERNAL-VENDOR probe for the Bedrock adapter (freerouter-dd5). It performs
// a genuine Converse round-trip against LIVE AWS Bedrock in a real region — nothing mocked, the
// real SDK client built from the ambient AWS credential chain.
//
// It is GATED behind the `livevendor` build tag and is deliberately NOT part of the default
// `go test ./...` gate: it needs real AWS credentials + Bedrock model access, and a keyed third
// party must never gate CI (a flaky test is a broken test — CLAUDE.md rule 8). The always-green
// ground-source proof lives in bedrock_test.go, which drives this same translation code through
// a FAKE Converse client. This probe SKIPS when no region/credentials are configured.
//
// Run it explicitly (needs AWS creds with bedrock:InvokeModel for the model, in the region):
//
//	AWS_REGION=us-east-1 go test -tags livevendor -run Live ./internal/adapter/bedrock/...
//
// BOUNDARY (unchanged live): the adapter meters nothing. It relays Bedrock's token envelope and
// injects no cost/is_byok; this test asserts that against the real vendor.
package bedrock

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// liveModel is a broadly-available Converse model; override with BEDROCK_LIVE_MODEL.
const liveModel = "bedrock/claude-haiku-4-5"

func liveAdapter(t *testing.T) (*Adapter, context.Context, context.CancelFunc) {
	t.Helper()
	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = os.Getenv("AWS_DEFAULT_REGION")
	}
	if region == "" {
		t.Skip("AWS_REGION unset — skipping live Bedrock probe (not a CI gate)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	a, err := New(ctx, Config{
		Region:       region,
		RoleARN:      os.Getenv("BEDROCK_ROLE_ARN"),
		RelayRoleARN: os.Getenv("BEDROCK_RELAY_ROLE_ARN"),
	})
	if err != nil {
		cancel()
		t.Fatalf("New (live): %v", err)
	}
	return a, ctx, cancel
}

func liveModelID() string {
	if m := os.Getenv("BEDROCK_LIVE_MODEL"); m != "" {
		return m
	}
	return liveModel
}

// TestLive_ChatRoundTrip performs a real non-streaming Converse round-trip against live Bedrock.
func TestLive_ChatRoundTrip(t *testing.T) {
	a, ctx, cancel := liveAdapter(t)
	defer cancel()

	maxTok := 32
	resp, err := a.Chat(ctx, adapter.ChatRequest{
		Model:     liveModelID(),
		MaxTokens: &maxTok,
		Messages:  []adapter.Message{{Role: "user", Content: adapter.TextContent("Reply with exactly the word: pong")}},
	})
	if err != nil {
		t.Fatalf("live Converse round-trip failed (creds/model-access issue; not a CI gate): %v", err)
	}
	if resp.Object != "chat.completion" {
		t.Errorf("object = %q, want chat.completion", resp.Object)
	}
	if len(resp.Choices) == 0 || strings.TrimSpace(string(resp.Choices[0].Message.Content)) == "" {
		t.Fatalf("no assistant content from live vendor: %+v", resp.Choices)
	}
	if resp.Usage == nil || resp.Usage.PromptTokens == 0 {
		t.Errorf("live response missing relayed usage: %+v", resp.Usage)
	}
	raw, _ := json.Marshal(resp)
	for _, forbidden := range []string{`"cost"`, `"is_byok"`} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("live response contains %s — metering leaked into the adapter", forbidden)
		}
	}
	t.Logf("LIVE completion: model=%s content=%q finish=%s usage(in=%d out=%d)",
		resp.Model, string(resp.Choices[0].Message.Content), resp.Choices[0].FinishReason,
		resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
}

// TestLive_ChatStream performs a real streaming Converse round-trip against live Bedrock.
func TestLive_ChatStream(t *testing.T) {
	a, ctx, cancel := liveAdapter(t)
	defer cancel()

	var chunks int
	var content strings.Builder
	var usage *adapter.Usage
	err := a.ChatStream(ctx, adapter.ChatRequest{
		Model:    liveModelID(),
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("Say hello in three words.")}},
	}, func(c adapter.ChatChunk) error {
		chunks++
		for _, ch := range c.Choices {
			content.WriteString(ch.Delta.Content)
		}
		if c.Usage != nil {
			usage = c.Usage
		}
		return nil
	})
	if err != nil {
		t.Fatalf("live ConverseStream failed (creds/model-access issue; not a CI gate): %v", err)
	}
	if chunks == 0 {
		t.Fatal("live stream produced no chunks")
	}
	if usage == nil {
		t.Error("live stream never emitted a final usage chunk (router settles against this)")
	}
	t.Logf("LIVE streamed %d chunks; content=%q", chunks, content.String())
}
