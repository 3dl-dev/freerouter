package parity_test

// routing_parity_test.go is the ORACLE-DERIVED routing-conformance harness (openrouter-parity
// epic #1 outcome G, Layer 1 — NO OpenRouter key). It proves freerouter's PURE resolver
// (internal/catalog.Resolve) reproduces the endpoint ORDERING/FILTERING OpenRouter's documented
// provider-preference rules imply, measured against REAL captured provider facets.
//
// THE ONE RULE (docs/dev/parity-harness.md): the captured fixture IS the truth. For each
// representative multi-provider model captured under test/oracle/openrouter/endpoints/, the test
// builds a freerouter Catalog whose endpoints carry the SAME facets the oracle reported for that
// model's REAL providers (vendor=tag, price, context, supported_parameters), then asserts Resolve
// matches an expected ordering/set DERIVED PROGRAMMATICALLY from the fixture data — never a
// hand-written OpenRouter expectation. A re-capture (oracle change) flows straight in with no
// code edit.
//
// Coverage of provider preferences against the captured facets:
//   - sort:price / :floor  → cheapest-completion-first == oracle endpoints sorted by price.
//   - order:[…]            → exact captured-vendor sequence (+ unlisted to the tail).
//   - only / ignore        → the filtered captured-vendor set.
//   - require_parameters   → the set whose captured supported_parameters ⊇ the request's params.
//   - max_price.completion → the set under a ceiling derived from the captured prices.
//   - models[] partition   → cross-model fallback ordering across two captured models.
//   - quantizations        → the set whose captured quantization == a concrete quant value
//     drawn from the fixture. freerouter-49e wired quant end-to-end (adapter.Model.Quantization
//     → catalog.buildEndpoint → Endpoint.Quantization → the resolver's quantizations filter), so
//     this is now a REAL oracle-derived conformance assertion, not a gap-lock.
//
// data_collection:deny / zdr are not asserted from THIS (/endpoints) surface — it carries no
// per-endpoint data policy — but they are NO LONGER an unproven gap: the data-policy routing
// VERIFICATION now lives in providers_policy_parity_test.go, anchored to the captured
// /providers directory (test/oracle/openrouter/providers.json). The honest finding there:
// OpenRouter's PUBLIC surface publishes only the data-REGION (headquarters/datacenters) + the
// policy-doc URLs per provider, NOT structured retention/trains-on-prompts/ZDR flags — so the
// region/ToS dimension is sourced + asserted oracle-derived, the deny/zdr KNOBS are asserted to
// match the oracle's documented ProviderPreferences schema, the FILTER is proven over the real
// onboarded vendors' declared DataPolicy, and the missing structured retention/training values
// are recorded UNVERIFIED (not fabricated) with a ratchet that fires if OpenRouter ever exposes
// them. The pure data-policy filter mechanics remain covered in internal/catalog's white-box tests.

import (
	"context"
	"reflect"
	"sort"
	"strconv"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/parity"
)

// routeFake is a minimal adapter.Provider carrying one model's facets — the catalog only needs
// Descriptor + Models to index routing/pricing; Chat/ChatStream never run in resolver tests.
type routeFake struct {
	slug  string
	model adapter.Model
}

func (p routeFake) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{Slug: p.slug}
}
func (p routeFake) Models(context.Context) ([]adapter.Model, error) {
	return []adapter.Model{p.model}, nil
}
func (p routeFake) Chat(context.Context, adapter.ChatRequest) (adapter.ChatResponse, error) {
	return adapter.ChatResponse{}, nil
}
func (p routeFake) ChatStream(context.Context, adapter.ChatRequest, func(adapter.ChatChunk) error) error {
	return nil
}

// oraclePerMTok mirrors catalog.perTokenToPerMTok EXACTLY (parse USD/token, scale to USD/MTok;
// blank/malformed → 0). Using the same computation on the same captured strings means the
// expected orderings this file derives compare bit-for-bit against what the resolver computes.
func oraclePerMTok(usdPerToken string) float64 {
	if usdPerToken == "" {
		return 0
	}
	v, err := strconv.ParseFloat(usdPerToken, 64)
	if err != nil {
		return 0
	}
	return v * 1_000_000
}

// catalogFromOracle builds a freerouter Catalog from a captured endpoints fixture: one endpoint
// per oracle provider, vendor = the oracle Tag (its UNIQUE routing key), carrying the captured
// price / context / supported_parameters. Registration order == fixture order, so the resolver's
// stable-sort base order matches the order this file derives expectations from. It fails if the
// fixture has duplicate tags (which would collapse endpoints via replace-in-place).
func catalogFromOracle(t *testing.T, fx *parity.EndpointsFixture) *catalog.Catalog {
	t.Helper()
	c := catalog.New()
	seen := map[string]bool{}
	for _, e := range fx.Endpoints {
		if e.Tag == "" {
			t.Fatalf("oracle endpoint for %s has empty tag (provider %q) — cannot key a vendor on it", fx.ModelID, e.ProviderName)
		}
		if seen[e.Tag] {
			t.Fatalf("oracle fixture %s has duplicate tag %q — endpoints would collapse", fx.ModelID, e.Tag)
		}
		seen[e.Tag] = true
		m := adapter.Model{
			ID:                  fx.ModelID,
			ContextLength:       e.ContextLength,
			Pricing:             adapter.Pricing{Prompt: e.Pricing.Prompt, Completion: e.Pricing.Completion, Request: e.Pricing.Request, Image: e.Pricing.Image},
			SupportedParameters: e.SupportedParameters,
			// Carry the SAME per-endpoint quantization the oracle reported, exactly as price /
			// context / params are carried, so the resolver's quantizations filter is proven
			// against real captured facets (freerouter-49e).
			Quantization: e.Quantization,
		}
		if err := c.Register(context.Background(), routeFake{slug: e.Tag, model: m}); err != nil {
			t.Fatalf("register oracle endpoint %q for %s: %v", e.Tag, fx.ModelID, err)
		}
	}
	return c
}

// tags returns the vendor (tag) sequence of a resolved candidate list.
func tags(eps []catalog.Endpoint) []string {
	out := make([]string, len(eps))
	for i, e := range eps {
		out[i] = e.Vendor
	}
	return out
}

// tagSet returns the vendor (tag) set of a resolved candidate list.
func tagSet(eps []catalog.Endpoint) map[string]bool {
	s := map[string]bool{}
	for _, e := range eps {
		s[e.Vendor] = true
	}
	return s
}

func rseed(v int64) *int64 { return &v }

// oracleSortedByPriceTags derives the EXPECTED sort:price ordering from the fixture: a STABLE
// sort by (completion per-MTok asc, prompt per-MTok asc), tie-preserving registration order —
// byte-for-byte the resolver's own price comparator.
func oracleSortedByPriceTags(fx *parity.EndpointsFixture) []string {
	idx := make([]int, len(fx.Endpoints))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		ea, eb := fx.Endpoints[idx[a]], fx.Endpoints[idx[b]]
		ca, cb := oraclePerMTok(ea.Pricing.Completion), oraclePerMTok(eb.Pricing.Completion)
		if ca != cb {
			return ca < cb
		}
		return oraclePerMTok(ea.Pricing.Prompt) < oraclePerMTok(eb.Pricing.Prompt)
	})
	out := make([]string, len(idx))
	for i, j := range idx {
		out[i] = fx.Endpoints[j].Tag
	}
	return out
}

// TestRoutingConformance_AgainstCapturedEndpoints is the table-driven core: for EVERY captured
// endpoints fixture it proves each provider-preference against the model's real providers.
func TestRoutingConformance_AgainstCapturedEndpoints(t *testing.T) {
	models, err := parity.ListEndpointFixtures()
	if err != nil {
		t.Fatalf("list endpoint fixtures: %v", err)
	}
	if len(models) == 0 {
		t.Fatal("no captured endpoints fixtures found — run `make oracle-capture`")
	}
	t.Logf("routing-conformance oracle: %d captured multi-provider model(s): %v", len(models), models)

	for _, modelID := range models {
		fx, err := parity.LoadEndpoints(modelID)
		if err != nil {
			t.Fatalf("load endpoints %q: %v", modelID, err)
		}
		t.Run(modelID, func(t *testing.T) {
			t.Logf("%s: %d captured provider endpoints", fx.ModelID, len(fx.Endpoints))

			// ── sort:price → cheapest completion first (== oracle sorted by price) ──────────
			t.Run("sort_price", func(t *testing.T) {
				want := oracleSortedByPriceTags(fx)
				c := catalogFromOracle(t, fx)
				res, err := c.Resolve(catalog.RouteSpec{
					Models: []string{fx.ModelID},
					Prefs:  catalog.ProviderPrefs{Sort: "price"},
					Seed:   rseed(1),
				})
				if err != nil {
					t.Fatalf("Resolve sort:price: %v", err)
				}
				if got := tags(res.Candidates); !reflect.DeepEqual(got, want) {
					t.Fatalf("sort:price order\n got=%v\nwant=%v (oracle endpoints sorted by completion price)", got, want)
				}
			})

			// ── :floor variant desugars to sort:price → identical ordering ──────────────────
			t.Run("variant_floor", func(t *testing.T) {
				want := oracleSortedByPriceTags(fx)
				c := catalogFromOracle(t, fx)
				res, err := c.Resolve(catalog.RouteSpec{Models: []string{fx.ModelID + ":floor"}, Seed: rseed(1)})
				if err != nil {
					t.Fatalf("Resolve :floor: %v", err)
				}
				if got := tags(res.Candidates); !reflect.DeepEqual(got, want) {
					t.Fatalf(":floor order\n got=%v\nwant=%v", got, want)
				}
			})

			// ── order:[…] → EXACT captured-vendor sequence (all tags, reversed) ─────────────
			t.Run("order_exact_sequence", func(t *testing.T) {
				want := make([]string, len(fx.Endpoints))
				for i, e := range fx.Endpoints {
					want[len(fx.Endpoints)-1-i] = e.Tag // request the reverse of registration order
				}
				c := catalogFromOracle(t, fx)
				res, err := c.Resolve(catalog.RouteSpec{
					Models: []string{fx.ModelID},
					Prefs:  catalog.ProviderPrefs{Order: want},
					Seed:   rseed(1),
				})
				if err != nil {
					t.Fatalf("Resolve order: %v", err)
				}
				if got := tags(res.Candidates); !reflect.DeepEqual(got, want) {
					t.Fatalf("order sequence\n got=%v\nwant=%v (exact requested order)", got, want)
				}
			})

			// ── only → keep ONLY the named captured vendors (set) ───────────────────────────
			t.Run("only_filters_vendor_set", func(t *testing.T) {
				if len(fx.Endpoints) < 2 {
					t.Skip("need >=2 endpoints to prove only-subset")
				}
				keep := []string{fx.Endpoints[0].Tag, fx.Endpoints[1].Tag}
				wantSet := map[string]bool{keep[0]: true, keep[1]: true}
				c := catalogFromOracle(t, fx)
				res, err := c.Resolve(catalog.RouteSpec{
					Models: []string{fx.ModelID},
					Prefs:  catalog.ProviderPrefs{Only: keep},
					Seed:   rseed(1),
				})
				if err != nil {
					t.Fatalf("Resolve only: %v", err)
				}
				if got := tagSet(res.Candidates); !reflect.DeepEqual(got, wantSet) {
					t.Fatalf("only set\n got=%v\nwant=%v", got, wantSet)
				}
			})

			// ── ignore → drop the named captured vendors (set) ──────────────────────────────
			t.Run("ignore_filters_vendor_set", func(t *testing.T) {
				drop := fx.Endpoints[0].Tag
				wantSet := map[string]bool{}
				for _, e := range fx.Endpoints {
					if e.Tag != drop {
						wantSet[e.Tag] = true
					}
				}
				c := catalogFromOracle(t, fx)
				res, err := c.Resolve(catalog.RouteSpec{
					Models: []string{fx.ModelID},
					Prefs:  catalog.ProviderPrefs{Ignore: []string{drop}},
					Seed:   rseed(1),
				})
				if err != nil {
					t.Fatalf("Resolve ignore: %v", err)
				}
				if got := tagSet(res.Candidates); !reflect.DeepEqual(got, wantSet) {
					t.Fatalf("ignore set\n got=%v\nwant=%v (all but %q)", got, wantSet, drop)
				}
			})

			// ── require_parameters → the set whose captured supported_parameters ⊇ request ──
			t.Run("require_parameters_filters_by_captured_params", func(t *testing.T) {
				param, ok := discriminatingParam(fx)
				if !ok {
					t.Skip("no parameter is supported by some-but-not-all captured endpoints for this model")
				}
				wantSet := map[string]bool{}
				for _, e := range fx.Endpoints {
					if contains(e.SupportedParameters, param) {
						wantSet[e.Tag] = true
					}
				}
				c := catalogFromOracle(t, fx)
				res, err := c.Resolve(catalog.RouteSpec{
					Models: []string{fx.ModelID},
					Prefs:  catalog.ProviderPrefs{RequireParameters: true},
					Params: catalog.RequestedParams{Names: map[string]struct{}{param: {}}},
					Seed:   rseed(1),
				})
				if err != nil {
					// require_parameters can filter to zero — that is ErrNoEndpoints, but our
					// discriminating param is supported by >=1 endpoint, so a result is expected.
					t.Fatalf("Resolve require_parameters(%q): %v", param, err)
				}
				if got := tagSet(res.Candidates); !reflect.DeepEqual(got, wantSet) {
					t.Fatalf("require_parameters(%q) set\n got=%v\nwant=%v", param, got, wantSet)
				}
			})

			// ── max_price.completion → the set under a ceiling DERIVED from captured prices ──
			t.Run("max_price_completion_filters_by_captured_prices", func(t *testing.T) {
				byPrice := oracleSortedByPriceTags(fx)
				// Ceiling = the completion price of the median endpoint (a real captured price),
				// so the expected surviving set is non-trivial and boundary-exact.
				mid := byPrice[len(byPrice)/2]
				ceiling := oraclePerMTok(completionFor(fx, mid))
				wantSet := map[string]bool{}
				for _, e := range fx.Endpoints {
					if oraclePerMTok(e.Pricing.Completion) <= ceiling {
						wantSet[e.Tag] = true
					}
				}
				c := catalogFromOracle(t, fx)
				res, err := c.Resolve(catalog.RouteSpec{
					Models: []string{fx.ModelID},
					Prefs:  catalog.ProviderPrefs{MaxPrice: catalog.MaxPrice{Completion: &ceiling}},
					Seed:   rseed(1),
				})
				if err != nil {
					t.Fatalf("Resolve max_price: %v", err)
				}
				if got := tagSet(res.Candidates); !reflect.DeepEqual(got, wantSet) {
					t.Fatalf("max_price.completion<=%.6g set\n got=%v\nwant=%v", ceiling, got, wantSet)
				}
			})

			// ── quantizations → the set whose captured quant == a concrete oracle value ─────
			// freerouter-49e wired quant end-to-end (adapter.Model.Quantization →
			// catalog.buildEndpoint → Endpoint.Quantization → the resolver's quantizations
			// filter). catalogFromOracle now carries each endpoint's REAL captured quantization,
			// so this is a genuine oracle-derived conformance assertion: request a concrete quant
			// value drawn FROM the fixture and prove Resolve keeps EXACTLY the endpoints whose
			// captured quantization equals it (an unknown/"" or differently-quantized endpoint is
			// excluded — the resolver cannot prove it matches the requested quant).
			t.Run("quantizations_filters_by_captured_quant", func(t *testing.T) {
				quant, ok := concreteQuant(fx)
				if !ok {
					t.Skip("oracle reported no concrete quantization for this model's endpoints")
				}
				wantSet := map[string]bool{}
				for _, e := range fx.Endpoints {
					if e.Quantization == quant {
						wantSet[e.Tag] = true
					}
				}
				c := catalogFromOracle(t, fx)
				res, err := c.Resolve(catalog.RouteSpec{
					Models: []string{fx.ModelID},
					Prefs:  catalog.ProviderPrefs{Quantizations: []string{quant}},
					Seed:   rseed(1),
				})
				if err != nil {
					// The chosen quant is held by >=1 captured endpoint, so a result is expected.
					t.Fatalf("Resolve quantizations([%q]): %v", quant, err)
				}
				if got := tagSet(res.Candidates); !reflect.DeepEqual(got, wantSet) {
					t.Fatalf("quantizations([%q]) set\n got=%v\nwant=%v (endpoints whose captured quantization == %q)",
						quant, got, wantSet, quant)
				}
				// Prove it genuinely FILTERS whenever the fixture carries a second quant value:
				// at least one captured endpoint must have been dropped.
				if len(wantSet) == len(fx.Endpoints) {
					t.Logf("all %d captured endpoints share quantization %q — filter kept them all (no partition to prove here)", len(fx.Endpoints), quant)
				}
			})
		})
	}
}

// TestRoutingConformance_ModelsArrayPartition proves the models[] fallback ordering across TWO
// captured models: RouteSpec.Models = [primary, fallback] yields ALL of the primary model's
// (price-sorted) endpoints BEFORE any of the fallback model's — the model-partition rule, proven
// against two real captured provider sets.
func TestRoutingConformance_ModelsArrayPartition(t *testing.T) {
	models, err := parity.ListEndpointFixtures()
	if err != nil {
		t.Fatalf("list endpoint fixtures: %v", err)
	}
	if len(models) < 2 {
		t.Skip("need >=2 captured models to prove models[] partition")
	}
	// Deterministic pick: the two lexicographically-first captured model ids.
	sort.Strings(models)
	primaryID, fallbackID := models[0], models[1]
	pfx, err := parity.LoadEndpoints(primaryID)
	if err != nil {
		t.Fatalf("load %q: %v", primaryID, err)
	}
	ffx, err := parity.LoadEndpoints(fallbackID)
	if err != nil {
		t.Fatalf("load %q: %v", fallbackID, err)
	}

	// One catalog holding both models' real endpoints.
	c := catalog.New()
	registerAll(t, c, pfx)
	registerAll(t, c, ffx)

	res, err := c.Resolve(catalog.RouteSpec{
		Models: []string{primaryID, fallbackID},
		Prefs:  catalog.ProviderPrefs{Sort: "price"},
		Seed:   rseed(1),
	})
	if err != nil {
		t.Fatalf("Resolve models[]: %v", err)
	}

	wantPrimary := oracleSortedByPriceTags(pfx)
	wantFallback := oracleSortedByPriceTags(ffx)
	want := append(append([]string{}, wantPrimary...), wantFallback...)
	if got := tags(res.Candidates); !reflect.DeepEqual(got, want) {
		t.Fatalf("models[] partition ordering\n got=%v\nwant=%v (primary %s endpoints price-sorted, then fallback %s)",
			got, want, primaryID, fallbackID)
	}
	if res.ModelForID != primaryID {
		t.Fatalf("ModelForID = %q, want primary %q", res.ModelForID, primaryID)
	}
}

// registerAll registers every endpoint of one fixture into c (vendor = oracle tag).
func registerAll(t *testing.T, c *catalog.Catalog, fx *parity.EndpointsFixture) {
	t.Helper()
	for _, e := range fx.Endpoints {
		m := adapter.Model{
			ID:                  fx.ModelID,
			ContextLength:       e.ContextLength,
			Pricing:             adapter.Pricing{Prompt: e.Pricing.Prompt, Completion: e.Pricing.Completion},
			SupportedParameters: e.SupportedParameters,
		}
		if err := c.Register(context.Background(), routeFake{slug: e.Tag, model: m}); err != nil {
			t.Fatalf("register %q: %v", e.Tag, err)
		}
	}
}

// discriminatingParam returns a parameter supported by SOME-but-not-all captured endpoints (so a
// require_parameters filter genuinely partitions the set), picking the lexicographically-first
// such param for determinism. ok is false if every endpoint supports the identical param set.
func discriminatingParam(fx *parity.EndpointsFixture) (string, bool) {
	union := map[string]int{}
	for _, e := range fx.Endpoints {
		for _, p := range e.SupportedParameters {
			union[p]++
		}
	}
	total := len(fx.Endpoints)
	var candidates []string
	for p, n := range union {
		if n > 0 && n < total {
			candidates = append(candidates, p)
		}
	}
	if len(candidates) == 0 {
		return "", false
	}
	sort.Strings(candidates)
	return candidates[0], true
}

// concreteQuant returns a CONCRETE quantization value (non-"", non-"unknown") drawn from the
// fixture's captured endpoints — the lexicographically-first such value, for determinism — so a
// quantizations filter has a real oracle value to select on. ok is false when no endpoint
// reports a concrete quant (the assertion then skips, exactly as the old gap-lock did).
func concreteQuant(fx *parity.EndpointsFixture) (string, bool) {
	var candidates []string
	seen := map[string]bool{}
	for _, e := range fx.Endpoints {
		q := e.Quantization
		if q == "" || q == "unknown" || seen[q] {
			continue
		}
		seen[q] = true
		candidates = append(candidates, q)
	}
	if len(candidates) == 0 {
		return "", false
	}
	sort.Strings(candidates)
	return candidates[0], true
}

// completionFor returns the captured completion price string of the endpoint with the given tag.
func completionFor(fx *parity.EndpointsFixture, tag string) string {
	for _, e := range fx.Endpoints {
		if e.Tag == tag {
			return e.Pricing.Completion
		}
	}
	return ""
}

func contains(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}
