package catalog_test

import (
	"context"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/catalog/health"
)

// hpModel is the shared model id the refresh-health tests register two vendors against.
const hpModel = "author/model"

// hpProvider registers one vendor serving hpModel. Chat/ChatStream are inert (these tests
// exercise indexing + resolution, not egress).
type hpProvider struct{ slug string }

func (p hpProvider) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{Slug: p.slug}
}
func (p hpProvider) Models(context.Context) ([]adapter.Model, error) {
	return []adapter.Model{{ID: hpModel, Name: hpModel, ContextLength: 8192,
		Pricing: adapter.Pricing{Prompt: "0.000001", Completion: "0.000002"}}}, nil
}
func (p hpProvider) Chat(context.Context, adapter.ChatRequest) (adapter.ChatResponse, error) {
	return adapter.ChatResponse{}, nil
}
func (p hpProvider) ChatStream(context.Context, adapter.ChatRequest, func(adapter.ChatChunk) error) error {
	return nil
}

func hpKey(vendor string) string { return vendor + "|" + hpModel }

// TestRefreshHealth_DrivesThroughputSort proves the resolver's sort:throughput orders by REAL
// measured throughput once RefreshHealth folds the metrics store into the catalog — not the
// nil→registration-tail behavior it has before any telemetry exists.
func TestRefreshHealth_DrivesThroughputSort(t *testing.T) {
	cat := catalog.New()
	// Register b FIRST, a SECOND, so registration order is [b, a]. Before telemetry, a
	// throughput sort (all Health nil) keeps that registration order.
	if err := cat.Register(context.Background(), hpProvider{slug: "b"}); err != nil {
		t.Fatalf("register b: %v", err)
	}
	if err := cat.Register(context.Background(), hpProvider{slug: "a"}); err != nil {
		t.Fatalf("register a: %v", err)
	}

	spec := catalog.RouteSpec{Models: []string{hpModel}, Prefs: catalog.ProviderPrefs{Sort: "throughput"}, Now: time.Now()}

	// BEFORE refresh: both endpoints have nil Health → registration order [b, a].
	res, err := cat.Resolve(spec)
	if err != nil {
		t.Fatalf("resolve (pre-refresh): %v", err)
	}
	if got := []string{res.Candidates[0].Vendor, res.Candidates[1].Vendor}; got[0] != "b" || got[1] != "a" {
		t.Fatalf("pre-refresh throughput order = %v, want [b a] (nil health → registration tail)", got)
	}

	// Record MEASURED throughput: a >> b (1000 vs 100 tokens/sec).
	store := health.NewStore()
	store.Record(hpKey("a"), health.Outcome{Success: true, Latency: 10 * time.Millisecond, OutputTokens: 1000, Duration: time.Second})
	store.Record(hpKey("b"), health.Outcome{Success: true, Latency: 50 * time.Millisecond, OutputTokens: 100, Duration: time.Second})
	cat.RefreshHealth(store)

	// AFTER refresh: sort:throughput now orders by measured tps → a before b.
	res, err = cat.Resolve(spec)
	if err != nil {
		t.Fatalf("resolve (post-refresh): %v", err)
	}
	if got := []string{res.Candidates[0].Vendor, res.Candidates[1].Vendor}; got[0] != "a" || got[1] != "b" {
		t.Fatalf("post-refresh throughput order = %v, want [a b] (measured throughput drives sort)", got)
	}
	// The measured health really landed on the endpoint (not left nil).
	if h := res.Candidates[0].Health; h.ThroughputTPS == nil || *h.ThroughputTPS != 1000 {
		t.Fatalf("endpoint a throughput = %v, want 1000 (measured)", h.ThroughputTPS)
	}
}

// TestRefreshHealth_DrivesLatencySort mirrors the above for sort:latency (lower is better).
func TestRefreshHealth_DrivesLatencySort(t *testing.T) {
	cat := catalog.New()
	if err := cat.Register(context.Background(), hpProvider{slug: "slow"}); err != nil {
		t.Fatalf("register slow: %v", err)
	}
	if err := cat.Register(context.Background(), hpProvider{slug: "fast"}); err != nil {
		t.Fatalf("register fast: %v", err)
	}
	store := health.NewStore()
	store.Record(hpKey("slow"), health.Outcome{Success: true, Latency: 500 * time.Millisecond, OutputTokens: 10, Duration: time.Second})
	store.Record(hpKey("fast"), health.Outcome{Success: true, Latency: 20 * time.Millisecond, OutputTokens: 10, Duration: time.Second})
	cat.RefreshHealth(store)

	res, err := cat.Resolve(catalog.RouteSpec{Models: []string{hpModel}, Prefs: catalog.ProviderPrefs{Sort: "latency"}, Now: time.Now()})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Candidates[0].Vendor != "fast" {
		t.Fatalf("latency sort primary = %q, want fast (lowest measured latency)", res.Candidates[0].Vendor)
	}
}

// TestLoadBalance_AvoidsOutagedEndpoint proves the DEFAULT (no sort) load-balance sinks a
// recently-outaged endpoint to the tail — it is never primary but is retained as a last-resort
// fallback — while a healthy endpoint always wins the primary slot.
func TestLoadBalance_AvoidsOutagedEndpoint(t *testing.T) {
	cat := catalog.New()
	if err := cat.Register(context.Background(), hpProvider{slug: "flaky"}); err != nil {
		t.Fatalf("register flaky: %v", err)
	}
	if err := cat.Register(context.Background(), hpProvider{slug: "steady"}); err != nil {
		t.Fatalf("register steady: %v", err)
	}

	outageAt := time.Unix(1_700_000_000, 0)
	store := health.NewStore(health.WithOutageThreshold(2), health.WithClock(func() time.Time { return outageAt }))
	// flaky: two consecutive failures → outage stamped at outageAt.
	store.Record(hpKey("flaky"), health.Outcome{Success: false})
	store.Record(hpKey("flaky"), health.Outcome{Success: false})
	// steady: healthy.
	store.Record(hpKey("steady"), health.Outcome{Success: true, Latency: 10 * time.Millisecond, OutputTokens: 10, Duration: time.Second})
	cat.RefreshHealth(store)

	// Decision clock 10s after the outage (< 30s window). Across MANY seeds the primary must
	// always be steady (flaky is sunk to the tail), and flaky must remain present as a fallback.
	now := outageAt.Add(10 * time.Second)
	for seed := int64(0); seed < 50; seed++ {
		s := seed
		res, err := cat.Resolve(catalog.RouteSpec{Models: []string{hpModel}, Now: now, Seed: &s})
		if err != nil {
			t.Fatalf("resolve (seed %d): %v", seed, err)
		}
		if len(res.Candidates) != 2 {
			t.Fatalf("seed %d: candidates = %d, want 2 (outaged endpoint retained as fallback)", seed, len(res.Candidates))
		}
		if res.Candidates[0].Vendor != "steady" {
			t.Fatalf("seed %d: primary = %q, want steady (outaged flaky avoided)", seed, res.Candidates[0].Vendor)
		}
		if res.Candidates[1].Vendor != "flaky" {
			t.Fatalf("seed %d: fallback = %q, want flaky (sunk to tail)", seed, res.Candidates[1].Vendor)
		}
	}

	// AFTER the window (40s later) the outage no longer applies — flaky can be primary again.
	sawFlakyPrimary := false
	past := outageAt.Add(40 * time.Second)
	for seed := int64(0); seed < 200; seed++ {
		s := seed
		res, _ := cat.Resolve(catalog.RouteSpec{Models: []string{hpModel}, Now: past, Seed: &s})
		if res.Candidates[0].Vendor == "flaky" {
			sawFlakyPrimary = true
			break
		}
	}
	if !sawFlakyPrimary {
		t.Fatal("after the outage window, flaky was never primary — avoidance did not lift")
	}
}

// TestLoadBalance_AllOutaged_StillRoutes: when EVERY endpoint is outaged, load-balance must
// still return them all (routing never fails for lack of a healthy endpoint).
func TestLoadBalance_AllOutaged_StillRoutes(t *testing.T) {
	cat := catalog.New()
	if err := cat.Register(context.Background(), hpProvider{slug: "x"}); err != nil {
		t.Fatalf("register x: %v", err)
	}
	if err := cat.Register(context.Background(), hpProvider{slug: "y"}); err != nil {
		t.Fatalf("register y: %v", err)
	}
	outageAt := time.Unix(1_700_000_000, 0)
	store := health.NewStore(health.WithOutageThreshold(1), health.WithClock(func() time.Time { return outageAt }))
	store.Record(hpKey("x"), health.Outcome{Success: false})
	store.Record(hpKey("y"), health.Outcome{Success: false})
	cat.RefreshHealth(store)

	s := int64(1)
	res, err := cat.Resolve(catalog.RouteSpec{Models: []string{hpModel}, Now: outageAt.Add(5 * time.Second), Seed: &s})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(res.Candidates) != 2 {
		t.Fatalf("all-outaged candidates = %d, want 2 (never fail routing)", len(res.Candidates))
	}
}
