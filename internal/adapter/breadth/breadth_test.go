package breadth

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/adapter/fireworks"
	"github.com/3dl-dev/freerouter/internal/adapter/hyperbolic"
	"github.com/3dl-dev/freerouter/internal/adapter/mistral"
	"github.com/3dl-dev/freerouter/internal/adapter/novita"
	"github.com/3dl-dev/freerouter/internal/adapter/together"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/parity"
)

// onboarded is the set of vendors this breadth epic added, each a real adapter.Provider. Every
// cross-vendor proof below iterates this set, so adding a vendor extends the proofs for free.
func onboarded() []adapter.Provider {
	return []adapter.Provider{
		together.New(),
		fireworks.New(),
		hyperbolic.New(),
		novita.New(),
		mistral.New(),
	}
}

// sharedLlama is the canonical id served by multiple onboarded vendors — the coexistence key.
const sharedLlama = "meta-llama/llama-3.3-70b-instruct"

// TestMultiEndpointCoexistence is the breadth × routing payoff: because several onboarded
// vendors serve the SAME model under the SAME canonical catalog id, registering them all into
// one catalog yields MULTIPLE routable endpoints for that id (distinct vendor slugs / distinct
// composite keys), while GET /models still collapses to a single canonical row. The routing
// engine (epic #1) selects among these endpoints; breadth is what gives it something to select.
func TestMultiEndpointCoexistence(t *testing.T) {
	c := catalog.New()
	for _, p := range onboarded() {
		if err := c.Register(context.Background(), p); err != nil {
			t.Fatalf("register %s: %v", p.Descriptor().Slug, err)
		}
	}

	eps, ok := c.Endpoints(sharedLlama)
	if !ok {
		t.Fatalf("no endpoints for shared model %q", sharedLlama)
	}
	if len(eps) < 2 {
		t.Fatalf("shared model %q has %d endpoint(s), want >= 2 (multi-vendor coexistence)", sharedLlama, len(eps))
	}

	// Every endpoint is a distinct vendor, and each carries the vendor's OWN list price (not a
	// shared one) — the resolver later sorts on exactly this.
	seenVendor := map[string]bool{}
	seenKey := map[string]bool{}
	for _, e := range eps {
		if e.Model.ID != sharedLlama {
			t.Errorf("endpoint model id = %q, want %q", e.Model.ID, sharedLlama)
		}
		if seenVendor[e.Vendor] {
			t.Errorf("duplicate vendor %q among coexisting endpoints", e.Vendor)
		}
		seenVendor[e.Vendor] = true
		if seenKey[e.Key] {
			t.Errorf("duplicate endpoint key %q", e.Key)
		}
		seenKey[e.Key] = true
		if e.Price.Prompt == "" {
			t.Errorf("endpoint %q carries no list price", e.Key)
		}
	}
	t.Logf("shared model %q coexists across %d vendor endpoints: %v", sharedLlama, len(eps), keys(seenVendor))

	// GET /models collapses the coexisting endpoints to exactly ONE canonical row for the id.
	rows := 0
	for _, m := range c.Models() {
		if m.ID == sharedLlama {
			rows++
		}
	}
	if rows != 1 {
		t.Errorf("GET /models shows %d rows for %q, want exactly 1 canonical row", rows, sharedLlama)
	}

	// The endpoint-qualified PriceSource carries a per-endpoint composite key at each vendor's
	// own price (routing-engine outcome C), so the meter settles the actually-served endpoint.
	ps := c.PriceSource()
	for _, e := range eps {
		got, ok := ps.Price(e.Key)
		if !ok {
			t.Errorf("PriceSource missing composite key %q", e.Key)
			continue
		}
		want := catalog.ListPriceToMeterPrice(e.Price)
		if got != want {
			t.Errorf("PriceSource[%q] = %+v, want endpoint's own list price %+v", e.Key, got, want)
		}
	}
}

// TestEveryOnboardedModelRegistersAndRoutes proves the whole breadth catalog is real: every
// model every onboarded vendor declares becomes Route()-able under its vendor slug with a
// non-zero settled price available (never-bill-0 at the catalog level).
func TestEveryOnboardedModelRegistersAndRoutes(t *testing.T) {
	total := 0
	for _, p := range onboarded() {
		c := catalog.New()
		if err := c.Register(context.Background(), p); err != nil {
			t.Fatalf("register %s: %v", p.Descriptor().Slug, err)
		}
		models, err := p.Models(context.Background())
		if err != nil {
			t.Fatalf("%s Models: %v", p.Descriptor().Slug, err)
		}
		if len(models) == 0 {
			t.Errorf("vendor %s registered zero models", p.Descriptor().Slug)
		}
		for _, m := range models {
			_, vendor, routed, ok := c.Route(m.ID)
			if !ok {
				t.Errorf("%s: model %q did not become routable", p.Descriptor().Slug, m.ID)
				continue
			}
			if vendor != p.Descriptor().Slug {
				t.Errorf("model %q routed to vendor %q, want %q", m.ID, vendor, p.Descriptor().Slug)
			}
			if routed.Pricing.Prompt == "0" && routed.Pricing.Completion == "0" {
				t.Errorf("%s: model %q is priced 0/0 — never bill 0 while billable", p.Descriptor().Slug, m.ID)
			}
			if _, ok := c.PriceSource().Price(m.ID); !ok {
				t.Errorf("%s: model %q has no PriceSource entry", p.Descriptor().Slug, m.ID)
			}
			total++
		}
	}
	t.Logf("onboarded breadth: %d models across %d vendors register and route", total, len(onboarded()))
}

// TestOnboardedModelsAreOracleShaped cross-checks every onboarded vendor's normalized model
// object against the CAPTURED OpenRouter oracle schema (test/oracle/openrouter/, derived from
// the OpenAPI `Model` component enriched with the live models.json corpus). It asserts SHAPE
// conformance — a drop-in OpenRouter client parses our model object with no divergent field
// name or divergent type — NOT id equality (the oracle namespaces differently and its captured
// ids are anonymized). This reuses the internal/parity harness the same way the gateway's own
// /models parity test does.
func TestOnboardedModelsAreOracleShaped(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}
	live, err := parity.LoadModels()
	if err != nil {
		t.Fatalf("load oracle models: %v", err)
	}
	modelSchema := openapi.ObjectSchema("Model").EnrichTypes(live.Data)
	if modelSchema == nil {
		t.Fatal("oracle has no `Model` component schema")
	}
	pricingComp := openapi.RefComponent("Model", "pricing")
	if pricingComp == "" {
		t.Fatal("oracle Model has no pricing $ref component")
	}
	pricingSchema := openapi.ObjectSchema(pricingComp).EnrichTypes(collectNested(live.Data, "pricing"))

	checked := 0
	for _, p := range onboarded() {
		models, err := p.Models(context.Background())
		if err != nil {
			t.Fatalf("%s Models: %v", p.Descriptor().Slug, err)
		}
		for _, m := range models {
			obj := toMap(t, m)

			// `links` is a HANDLER-populated field (models.go derives it from the
			// /models/:author/:slug/endpoints route, freerouter-fb7) — an ADAPTER's raw
			// Model legitimately leaves it null. This test checks adapter-owned shape;
			// the handler-level `links` conformance is proven by internal/parity's
			// models-parity test. Drop it before the adapter-level oracle compare.
			delete(obj, "links")

			// Top-level model object: drop-in parseable against the oracle Model shape.
			r := parity.Compare(p.Descriptor().Slug+" model "+m.ID+" vs oracle `Model`", obj, modelSchema)
			if !r.DropInParseable() {
				t.Errorf("model %q is not oracle-drop-in-parseable:\n%s", m.ID, r.String())
			}

			// Nested pricing object: same drop-in shape check against the oracle pricing component.
			pobj, ok := obj["pricing"].(map[string]any)
			if !ok {
				t.Errorf("model %q pricing is not an object", m.ID)
			} else {
				pr := parity.Compare(p.Descriptor().Slug+" pricing "+m.ID+" vs oracle `"+pricingComp+"`", pobj, pricingSchema)
				if !pr.DropInParseable() {
					t.Errorf("model %q pricing is not oracle-drop-in-parseable:\n%s", m.ID, pr.String())
				}
			}
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("no onboarded models were shape-checked")
	}
	t.Logf("oracle shape cross-check: %d onboarded models are drop-in parseable against the OpenRouter oracle", checked)
}

// toMap serializes a normalized adapter.Model to the generic JSON object shape the parity
// comparator consumes — the exact bytes a client would parse.
func toMap(t *testing.T, m adapter.Model) map[string]any {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal model: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal model: %v", err)
	}
	return obj
}

// collectNested pulls each object's nested `field` map from the live oracle corpus (mirrors the
// parity harness's own nested-enrichment corpus).
func collectNested(objs []map[string]any, field string) []map[string]any {
	var out []map[string]any
	for _, o := range objs {
		if m, ok := o[field].(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
