package hyperbolic

import (
	"context"
	"testing"

	"github.com/3dl-dev/freerouter/internal/catalog"
)

// TestCatalogRegistersOnboardedProvider proves the catalog-registration half of onboarding:
// the emitted Hyperbolic adapter registers into a *catalog.Catalog like any provider — Register
// discovers its normalized Models() and indexes each by its canonical author-namespaced id, so
// the router can Route() a request model to this provider and its vendor slug (the credential
// vendor at egress). Registering this vendor at the cold-start site is one line:
//
//	c.Register(ctx, hyperbolic.New())
//
// with the operator key read from hyperbolic.KeyEnv and handed to egress by the meter's
// Credential call — no per-vendor code.
func TestCatalogRegistersOnboardedProvider(t *testing.T) {
	a := New()

	c := catalog.New()
	if err := c.Register(context.Background(), a); err != nil {
		t.Fatalf("catalog.Register(hyperbolic): %v", err)
	}

	const modelID = "meta-llama/llama-3.3-70b-instruct"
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
	if _, ok := c.PriceSource().Price(modelID); !ok {
		t.Errorf("PriceSource has no entry for %q", modelID)
	}
}
