package fireworks

import (
	"context"
	"testing"

	"github.com/3dl-dev/freerouter/internal/catalog"
)

// TestCatalogRegistersOnboardedProvider proves the catalog-registration half of onboarding:
// the emitted Fireworks adapter registers into a *catalog.Catalog and each model is Route()-able
// by its canonical id under the fireworks vendor slug. Cold-start wiring is one line:
// c.Register(ctx, fireworks.New()).
func TestCatalogRegistersOnboardedProvider(t *testing.T) {
	c := catalog.New()
	if err := c.Register(context.Background(), New()); err != nil {
		t.Fatalf("catalog.Register(fireworks): %v", err)
	}
	const modelID = "meta-llama/llama-3.3-70b-instruct"
	prov, vendor, model, ok := c.Route(modelID)
	if !ok {
		t.Fatalf("Route(%q) not found after registration", modelID)
	}
	if vendor != Slug {
		t.Errorf("routed vendor = %q, want %q", vendor, Slug)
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
