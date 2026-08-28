package bedrock

import (
	"context"
	"strconv"
	"testing"

	"github.com/3dl-dev/freerouter/internal/catalog"
)

// TestCatalogRegistersBedrock proves the catalog-registration half of onboarding: the Bedrock
// adapter registers into a *catalog.Catalog like any provider — Register indexes its curated
// Models() by author/slug id, so the router can Route() a request model to this provider and
// its vendor slug (the credential vendor at egress). Registering is one line at cold start:
//
//	c.Register(ctx, bedrockAdapter)
//
// Discovery is static (no network), so a bare &Adapter{} with no SDK clients registers fine.
func TestCatalogRegistersBedrock(t *testing.T) {
	c := catalog.New()
	if err := c.Register(context.Background(), &Adapter{}); err != nil {
		t.Fatalf("catalog.Register(bedrock): %v", err)
	}

	// Every curated model routes to this provider under the bedrock vendor slug.
	for _, seed := range seeds {
		modelID := Slug + "/" + seed.slug
		prov, vendor, model, ok := c.Route(modelID)
		if !ok {
			t.Fatalf("Route(%q) not found after registration", modelID)
		}
		if vendor != Slug {
			t.Errorf("routed vendor = %q, want %q", vendor, Slug)
		}
		if prov == nil {
			t.Errorf("Route(%q) returned nil provider", modelID)
		}
		if model.ID != modelID {
			t.Errorf("routed model id = %q, want %q", model.ID, modelID)
		}
	}

	// The catalog exposes non-zero pricing bridged through ListPriceToMeterPrice for a
	// representative paid model — proving the list price survives the meter-price bridge.
	const opus = Slug + "/claude-opus-4-8"
	ps := c.PriceSource()
	price, ok := ps.Price(opus)
	if !ok {
		t.Fatalf("PriceSource has no entry for %q", opus)
	}
	if price.InputPerMTok <= 0 || price.OutputPerMTok <= 0 {
		t.Errorf("bridged price for %q has zero rate: %+v", opus, price)
	}
	// The bridge round-trips the seed rate: opus input list price is $5.00/MTok.
	if price.InputPerMTok != 5.0 || price.OutputPerMTok != 25.0 {
		t.Errorf("bridged opus price = %+v, want 5.0/25.0 per MTok (seed list price)", price)
	}

	// The aggregate catalog carries every curated model with a parseable USD list price.
	models := c.Models()
	if len(models) != len(seeds) {
		t.Fatalf("catalog has %d models, want %d curated", len(models), len(seeds))
	}
	for _, m := range models {
		if _, err := strconv.ParseFloat(m.Pricing.Prompt, 64); err != nil {
			t.Errorf("model %q prompt price %q is not a USD string", m.ID, m.Pricing.Prompt)
		}
		if _, err := strconv.ParseFloat(m.Pricing.Completion, 64); err != nil {
			t.Errorf("model %q completion price %q is not a USD string", m.ID, m.Pricing.Completion)
		}
	}
}
