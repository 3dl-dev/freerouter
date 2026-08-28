//go:build livepeer

// This is the REAL SECOND-FREEROUTER-INSTANCE round trip for the peer egress adapter
// (freerouter-74a DoD (b)). It performs a genuine streamed chat completion against a
// SECOND, independently-built freerouter core handler — internal/core.NewHandler wired to
// its OWN linked meter (a real SQLite-backed metering.Runtime, internal/metertest.New) and
// its OWN catalog + mock vendor upstream — reached over a real loopback HTTP socket. That
// second handler IS a real freerouter instance's metered /v1/chat/completions surface: the
// exact reserve→credential→egress→settle→SSE-relay code path a production gateway runs
// (internal/core/routing.go's streamMetered), not a hand-rolled stand-in for it. This test's
// peeradapter.Adapter — the code under review — dials that second instance exactly as it
// would dial a real federated peer, and the assertions prove BOTH sides: the adapter
// assembled the real streamed content, AND the second instance's own ledger settled a real
// charge for serving it.
//
// It is GATED behind the `livepeer` build tag, MIRRORING internal/settlementtest's livepeer
// gate and the repo's `livevendor` pattern (grep the repo for 'livevendor'): deliberately
// NOT part of the default `go test ./...` gate, because it boots a full second metering
// runtime + HTTP server and is a heavier integration test than the always-green conformance
// suite in peer_test.go. Unlike the settlementtest livepeer fixture it needs no external
// credential or live third party (everything here is two real in-process components talking
// over real loopback sockets), so it does not skip on an unset env var — it always runs
// under the tag.
//
//	go test -tags livepeer -run Livepeer ./internal/adapter/peer/...
package peer_test

import (
	"context"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
	peeradapter "github.com/3dl-dev/freerouter/internal/adapter/peer"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"

	"net/http/httptest"
)

// TestLivepeer_ChatStream_AgainstSecondFreerouterInstance drives a real streamed chat
// through the peer adapter against a genuinely independent second freerouter core handler.
func TestLivepeer_ChatStream_AgainstSecondFreerouterInstance(t *testing.T) {
	// The "seller" side: an independently-built freerouter instance — its own linked SQLite
	// meter, its own provisioned tenant tree, its own mock provider upstream, its own
	// catalog — exposed over a real loopback HTTP server. This is what our peer adapter will
	// dial, exactly as it would dial a real federated peer's OpenAI-compatible surface.
	f := metertest.New(t)
	f.Upstream.Reply = "hello from the second freerouter instance"
	cat := f.Catalog(t)
	price, ok := cat.PriceSource().Price(f.Model)
	if !ok {
		t.Fatalf("catalog has no price for %q", f.Model)
	}
	f.Runtime.SetPrice(f.Model, price)

	handler := core.NewHandler(core.Config{
		Meter:   f.Meter,
		Catalog: cat,
		Now:     func() time.Time { return time.Unix(1782900000, 0) },
		NewID:   func() string { return "chatcmpl-livepeer" },
	})
	peerInstance := httptest.NewServer(handler)
	defer peerInstance.Close()

	// The "buyer" side: the code under test. It dials peerInstance's REAL
	// /v1/chat/completions surface using a bearer credential (the tenant key
	// metertest.New minted on the seller side) — proving internal/peer.Transport's wire
	// mechanics interop with freerouter's OWN real chat-completions wire byte-for-byte,
	// not a hand-rolled approximation of it. (A nostr peer ad's declared Auth.Scheme is
	// always "none" — peer_test.go's always-green suite proves that keyless path; this
	// test proves Transport is not hardcoded to "none" and correctly rides a real
	// credential when the descriptor declares one, exactly as a future settlement
	// handshake (freerouter-971) would need.)
	desc := adapter.ProviderDescriptor{
		Slug:        "peer:livepeer-second-instance",
		DisplayName: "Second freerouter instance (livepeer test)",
		BaseURL:     peerInstance.URL,
		Auth:        adapter.Auth{Scheme: "bearer"},
		OpenAICompat: adapter.OpenAICompat{
			ChatCompletionsPath: "/v1/chat/completions",
			Discovery:           "static",
			Streaming:           "sse",
		},
		DataPolicy: adapter.DataPolicy{Retention: "unknown"},
	}
	models := []adapter.Model{{
		ID:            f.Model,
		CanonicalSlug: f.Model,
		Name:          f.Model,
		ContextLength: 8192,
		Architecture:  adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
	}}
	a := peeradapter.New(desc, models, nil)

	var chunks []adapter.ChatChunk
	ctx := adapter.WithProviderCredential(context.Background(), metertest.DevKey)
	err := a.ChatStream(ctx, adapter.ChatRequest{
		Model:    f.Model,
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("federation smoke test")}},
	}, func(c adapter.ChatChunk) error {
		chunks = append(chunks, c)
		return nil
	})
	if err != nil {
		t.Fatalf("ChatStream against second freerouter instance: %v", err)
	}

	got := assembleContent(chunks)
	if got != f.Upstream.Reply {
		t.Fatalf("assembled streamed content = %q, want %q (the second instance's own configured reply)", got, f.Upstream.Reply)
	}
	if len(chunks) == 0 {
		t.Fatal("no chunks streamed")
	}

	// INDEPENDENT proof this was a REAL round trip through the second instance's REAL
	// metering, not a bare stub: its own ledger settled a real charge for serving us, and
	// its own mock vendor upstream (one hop further down, on ITS side) actually got called.
	if got := f.Upstream.Calls(); got != 1 {
		t.Fatalf("second instance's vendor upstream was called %d times, want 1", got)
	}
	if got := f.RecordedEventCount(); got != 1 {
		t.Fatalf("second instance recorded %d usage events, want 1 (its ledger settled our request)", got)
	}
	tenant, err := f.Meter.Resolve(context.Background(), metertest.DevKey)
	if err != nil {
		t.Fatalf("resolve dev tenant on second instance: %v", err)
	}
	bal := f.Balance(t, tenant)
	wantBalance := metertest.DefaultRootBalanceMicro - f.CostMicro(f.Upstream.PromptTokens, f.Upstream.CompletionTokens)
	if bal.BalanceMicro != wantBalance {
		t.Fatalf("second instance's settled balance = %d, want %d", bal.BalanceMicro, wantBalance)
	}
}
