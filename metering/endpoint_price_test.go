package metering_test

import (
	"context"
	"testing"

	"github.com/3dl-dev/freerouter/metering"
)

// TestSameModelSettlesAtServedEndpointPrice is the load-bearing outcome-C proof: the
// SAME model id served by two different endpoints settles at each endpoint's OWN price.
// The meter composes the lookup key from the served Usage.Vendor + Usage.ModelID, so a
// PriceSource keyed on the composite "vendor|modelID" prices the actually-served endpoint
// — the parity requirement for usage.cost under multi-endpoint routing.
func TestSameModelSettlesAtServedEndpointPrice(t *testing.T) {
	ctx := context.Background()
	const startMicro = 100_000_000 // $100 — over-covers both settles
	m, d := bootNestedMeter(t, startMicro)

	// One model id "m" served by two endpoints at DIFFERENT prices, keyed on the
	// composite endpoint id the meter builds (vendor|modelID). A bare-model-id price
	// exists too (bootNestedMeter seeds "gpt-x", not "m") — seed "m" as the canonical
	// fallback so the pre-call estimate resolves.
	priceA := metering.Price{InputPerMTok: 1.0, OutputPerMTok: 2.0}
	priceB := metering.Price{InputPerMTok: 10.0, OutputPerMTok: 20.0}
	d.SetPrice("vendorA|m", priceA)
	d.SetPrice("vendorB|m", priceB)
	d.SetPrice("m", priceB) // canonical/fallback (estimate uses this; > priceA so it over-covers)

	const in, out = 1000, 1000
	wantA := priceA.CostUSD(in, out, 0, 0)
	wantB := priceB.CostUSD(in, out, 0, 0)
	if wantA == wantB {
		t.Fatal("test setup: the two endpoint prices must differ")
	}

	// Settle the same model id under vendorA → prices at A's rate.
	tenant, _ := m.Resolve(ctx, validKey)
	estA, _ := m.EstimateMicro(ctx, tenant, "m", in)
	resA, err := m.Reserve(ctx, tenant, estA)
	if err != nil {
		t.Fatalf("Reserve A: %v", err)
	}
	settledA, err := m.Settle(ctx, resA, metering.Usage{InputTokens: in, OutputTokens: out, ModelID: "m", Vendor: "vendorA"})
	if err != nil {
		t.Fatalf("Settle A: %v", err)
	}
	if settledA.CostUSD != wantA {
		t.Fatalf("vendorA settled cost = %v, want %v (A's own endpoint price)", settledA.CostUSD, wantA)
	}

	// Settle the SAME model id under vendorB → prices at B's rate, not A's.
	estB, _ := m.EstimateMicro(ctx, tenant, "m", in)
	resB, err := m.Reserve(ctx, tenant, estB)
	if err != nil {
		t.Fatalf("Reserve B: %v", err)
	}
	settledB, err := m.Settle(ctx, resB, metering.Usage{InputTokens: in, OutputTokens: out, ModelID: "m", Vendor: "vendorB"})
	if err != nil {
		t.Fatalf("Settle B: %v", err)
	}
	if settledB.CostUSD != wantB {
		t.Fatalf("vendorB settled cost = %v, want %v (B's own endpoint price)", settledB.CostUSD, wantB)
	}

	if settledA.CostUSD == settledB.CostUSD {
		t.Fatal("the same model id settled at the same cost on both endpoints — endpoint price not honored")
	}
}

// TestBareModelIDFallbackPrices proves the composite-key fallback: when no composite
// "vendor|modelID" key is registered (a single-endpoint deployment, or a caller with no
// served vendor), the meter falls back to the bare model id — so back-compat holds and
// the pre-call estimate (which has no vendor yet) still prices.
func TestBareModelIDFallbackPrices(t *testing.T) {
	ctx := context.Background()
	const startMicro = 100_000_000
	m, d := bootNestedMeter(t, startMicro)

	solo := metering.Price{InputPerMTok: 4.0, OutputPerMTok: 8.0}
	d.SetPrice("solo", solo) // ONLY a bare-model-id key; no composite registered
	want := solo.CostUSD(1000, 500, 0, 0)

	tenant, _ := m.Resolve(ctx, validKey)

	// A settle WITH a vendor whose composite key is absent falls back to the bare id.
	est, err := m.EstimateMicro(ctx, tenant, "solo", 1000) // estimate has no vendor → bare lookup
	if err != nil {
		t.Fatalf("EstimateMicro (bare fallback): %v", err)
	}
	res, err := m.Reserve(ctx, tenant, est)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	settled, err := m.Settle(ctx, res, metering.Usage{InputTokens: 1000, OutputTokens: 500, ModelID: "solo", Vendor: "somevendor"})
	if err != nil {
		t.Fatalf("Settle (bare fallback): %v", err)
	}
	if settled.CostUSD != want {
		t.Fatalf("fallback settled cost = %v, want %v (bare model-id price)", settled.CostUSD, want)
	}

	// A settle with NO vendor at all also resolves via the bare id.
	res2, err := m.Reserve(ctx, tenant, est)
	if err != nil {
		t.Fatalf("Reserve 2: %v", err)
	}
	settled2, err := m.Settle(ctx, res2, metering.Usage{InputTokens: 1000, OutputTokens: 500, ModelID: "solo", Vendor: ""})
	if err != nil {
		t.Fatalf("Settle (no vendor): %v", err)
	}
	if settled2.CostUSD != want {
		t.Fatalf("no-vendor settled cost = %v, want %v", settled2.CostUSD, want)
	}
}
