package groq

import (
	"context"
	"testing"

	"github.com/3dl-dev/freerouter/internal/catalog"
)

// TestCatalogRegistersOnboardedProvider proves the catalog-registration half of onboarding:
// the emitted Groq adapter registers into a *catalog.Catalog like any provider — Register
// live-discovers its normalized Models() over a real socket and indexes each by its
// author/slug id, so the router can Route() a request model to this provider and its vendor
// slug (the credential vendor at egress). This is the catalog entry the onboard-vendor skill
// produces.
//
// WIRING POINT (noted for the routing lane, freerouter-ffa): there is not yet a production
// cold-start site that builds the real *catalog.Catalog and registers providers (today only
// metertest builds one). When that site lands, registering this vendor is one line:
//
//	c.Register(ctx, groq.New())
//
// with the operator key read from groq.KeyEnv and handed to egress by the meter's Credential
// call — no per-vendor code. This test asserts that registration works today against the
// emitted adapter, so the wiring is a one-liner, not a code change.
func TestCatalogRegistersOnboardedProvider(t *testing.T) {
	srv := newVendorServer(t, nil)
	a := newAdapterFor(srv)

	c := catalog.New()
	if err := c.Register(context.Background(), a); err != nil {
		t.Fatalf("catalog.Register(groq): %v", err)
	}

	const modelID = "groq/llama-3.3-70b-versatile"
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
	// The inactive vendor model was dropped during normalization — not routable.
	if _, _, _, ok := c.Route("groq/retired-model"); ok {
		t.Error("inactive model unexpectedly routable")
	}
	// The catalog exposes a PriceSource over the registered model (list price → per-MTok).
	if _, ok := c.PriceSource().Price(modelID); !ok {
		t.Errorf("PriceSource has no entry for %q", modelID)
	}
}
