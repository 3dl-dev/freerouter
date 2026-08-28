package deepinfra

import (
	"context"
	"testing"

	"github.com/3dl-dev/freerouter/internal/catalog"
)

// TestCatalogRegistersOnboardedProvider proves the catalog-registration half of onboarding:
// the emitted DeepInfra adapter registers into a *catalog.Catalog like any provider —
// Register slurps its normalized Models() over a real socket and indexes each by its
// author/slug id, so the router can Route() a request model to this provider and its vendor
// slug (the credential vendor at egress). It also proves the curated LIST PRICE bridges
// through catalog.ListPriceToMeterPrice to a non-zero per-MTok meter rate — the single
// source of price the marketplace shows AND the meter settles against (freerouter-045).
//
// WIRING POINT (noted for the routing lane, freerouter-ffa): the production cold-start site
// that builds the real *catalog.Catalog registers this vendor in one line:
//
//	c.Register(ctx, deepinfra.New())
//
// with the operator key read from deepinfra.KeyEnv (fallback deepinfra.FallbackKeyEnv during
// cutover) and handed to egress by the meter's Credential call — no per-vendor code.
func TestCatalogRegistersOnboardedProvider(t *testing.T) {
	srv := newVendorServer(t, nil)
	a := newAdapterFor(srv)

	c := catalog.New()
	if err := c.Register(context.Background(), a); err != nil {
		t.Fatalf("catalog.Register(deepinfra): %v", err)
	}

	const modelID = "deepinfra/" + modelA
	prov, vendor, model, ok := c.Route(modelID)
	if !ok {
		t.Fatalf("Route(%q) not found after registration", modelID)
	}
	if vendor != Slug {
		t.Errorf("routed vendor = %q, want %q (credential vendor at egress)", vendor, Slug)
	}
	if model.ID != modelID {
		t.Errorf("routed model id = %q, want %q", model.ID, modelID)
	}
	if prov == nil {
		t.Fatal("Route returned a nil provider")
	}

	// The slurped model appears in the aggregate catalog with non-zero USD-string pricing.
	var found bool
	for _, m := range c.Models() {
		if m.ID == modelID {
			found = true
			if mustFloat(t, m.Pricing.Prompt) <= 0 || mustFloat(t, m.Pricing.Completion) <= 0 {
				t.Errorf("catalog model %q has non-positive list price: %+v", m.ID, m.Pricing)
			}
		}
	}
	if !found {
		t.Errorf("model %q not present in Catalog.Models()", modelID)
	}

	// The catalog's PriceSource bridges the curated list price to a non-zero per-MTok rate.
	pr, ok := c.PriceSource().Price(modelID)
	if !ok {
		t.Fatalf("PriceSource has no entry for %q", modelID)
	}
	if pr.InputPerMTok <= 0 || pr.OutputPerMTok <= 0 {
		t.Errorf("bridged meter price = %+v, want strictly positive per-MTok rates", pr)
	}
	t.Logf("routed %s via %s; bridged price in=%.4f out=%.4f /MTok",
		modelID, vendor, pr.InputPerMTok, pr.OutputPerMTok)
}
