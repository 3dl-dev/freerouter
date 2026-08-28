package catalog_test

import (
	"context"
	"fmt"
	"math"
	"sync"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
)

// fakeProvider is a minimal adapter.Provider whose catalog is fixed data (no egress) — the
// catalog only needs Descriptor + Models to index routing and pricing.
type fakeProvider struct {
	slug   string
	models []adapter.Model
}

func (p fakeProvider) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{Slug: p.slug}
}
func (p fakeProvider) Models(_ context.Context) ([]adapter.Model, error) { return p.models, nil }
func (p fakeProvider) Chat(context.Context, adapter.ChatRequest) (adapter.ChatResponse, error) {
	return adapter.ChatResponse{}, nil
}
func (p fakeProvider) ChatStream(context.Context, adapter.ChatRequest, func(adapter.ChatChunk) error) error {
	return nil
}

func TestRouteResolvesModelToProviderAndVendor(t *testing.T) {
	c := catalog.New()
	prov := fakeProvider{
		slug: "acme",
		models: []adapter.Model{
			{ID: "acme/large", Pricing: adapter.Pricing{Prompt: "0.000003", Completion: "0.000015"}},
		},
	}
	if err := c.Register(context.Background(), prov); err != nil {
		t.Fatalf("Register: %v", err)
	}

	gotProv, vendor, model, ok := c.Route("acme/large")
	if !ok {
		t.Fatal("Route(acme/large) not found")
	}
	if vendor != "acme" {
		t.Fatalf("vendor = %q, want acme", vendor)
	}
	if model.ID != "acme/large" {
		t.Fatalf("model id = %q, want acme/large", model.ID)
	}
	if gotProv == nil {
		t.Fatal("Route returned nil provider")
	}

	if _, _, _, ok := c.Route("nope/unknown"); ok {
		t.Fatal("Route(unknown) unexpectedly found")
	}
	if got := c.Models(); len(got) != 1 || got[0].ID != "acme/large" {
		t.Fatalf("Models() = %+v, want one acme/large", got)
	}
}

// TestPriceSourceConvertsListPriceToPerMTok is the core of DoD #4: the adapter's declared
// LIST PRICE (USD per token) becomes the per-MTok rate the linked meter settles against.
func TestPriceSourceConvertsListPriceToPerMTok(t *testing.T) {
	c := catalog.New()
	prov := fakeProvider{
		slug: "acme",
		models: []adapter.Model{{
			ID: "acme/large",
			// 3 USD / MTok input, 15 USD / MTok output, expressed per-token per the oracle.
			Pricing: adapter.Pricing{Prompt: "0.000003", Completion: "0.000015"},
		}},
	}
	if err := c.Register(context.Background(), prov); err != nil {
		t.Fatalf("Register: %v", err)
	}

	ps := c.PriceSource()
	price, ok := ps.Price("acme/large")
	if !ok {
		t.Fatal("PriceSource has no price for acme/large")
	}
	if math.Abs(price.InputPerMTok-3.0) > 1e-6 {
		t.Fatalf("InputPerMTok = %v, want ~3.0", price.InputPerMTok)
	}
	if math.Abs(price.OutputPerMTok-15.0) > 1e-6 {
		t.Fatalf("OutputPerMTok = %v, want ~15.0", price.OutputPerMTok)
	}
	if _, ok := ps.Price("acme/unknown"); ok {
		t.Fatal("PriceSource returned a price for an unknown model")
	}
}

// TestPriceSourceEndpointQualified is the core of outcome C: two vendors serving the SAME
// model id at DIFFERENT list prices produce two composite-keyed PriceSource entries
// (Endpoint.Key = vendor|modelID), each equal to that endpoint's list price bridged through
// ListPriceToMeterPrice — so the meter can settle the actually-served endpoint's own price.
// The canonical (first-registered) endpoint's price is ALSO registered under the bare model
// id, which is the meter's composite-key fallback (pre-call estimate / single-endpoint).
func TestPriceSourceEndpointQualified(t *testing.T) {
	c := catalog.New()
	a := fakeProvider{slug: "acme", models: []adapter.Model{{
		ID:      "meta/llama",
		Pricing: adapter.Pricing{Prompt: "0.000001", Completion: "0.000002"}, // 1 / 2 per MTok
	}}}
	b := fakeProvider{slug: "beta", models: []adapter.Model{{
		ID:      "meta/llama",
		Pricing: adapter.Pricing{Prompt: "0.000003", Completion: "0.000004"}, // 3 / 4 per MTok
	}}}
	if err := c.Register(context.Background(), a); err != nil {
		t.Fatalf("Register acme: %v", err)
	}
	if err := c.Register(context.Background(), b); err != nil {
		t.Fatalf("Register beta: %v", err)
	}

	ps := c.PriceSource()

	// Each endpoint is keyed on its composite Endpoint.Key, at its OWN list price.
	wantA := catalog.ListPriceToMeterPrice(adapter.Pricing{Prompt: "0.000001", Completion: "0.000002"})
	if got, ok := ps.Price("acme|meta/llama"); !ok || got != wantA {
		t.Fatalf("Price(acme|meta/llama) = %+v ok=%v, want %+v", got, ok, wantA)
	}
	wantB := catalog.ListPriceToMeterPrice(adapter.Pricing{Prompt: "0.000003", Completion: "0.000004"})
	if got, ok := ps.Price("beta|meta/llama"); !ok || got != wantB {
		t.Fatalf("Price(beta|meta/llama) = %+v ok=%v, want %+v", got, ok, wantB)
	}
	if wantA == wantB {
		t.Fatal("test setup: the two endpoint prices must differ")
	}

	// The bare model id resolves to the canonical (first-registered = acme) price — the
	// meter's composite-key fallback target.
	if got, ok := ps.Price("meta/llama"); !ok || got != wantA {
		t.Fatalf("Price(meta/llama) fallback = %+v ok=%v, want canonical %+v", got, ok, wantA)
	}
}

// TestConcurrentRegisterAndRoute is the race-detector proof for freerouter-9b6: a
// runtime-onboarded vendor is hot-Register()ed into the LIVE catalog while consumer requests
// are concurrently Route()ing and listing Models(). Run under `go test -race`, this fails if
// the post-boot register/route path is not mutex-protected. It asserts both no data race and
// that every hot-registered model becomes routable.
func TestConcurrentRegisterAndRoute(t *testing.T) {
	c := catalog.New()
	// Seed one vendor so readers have something to resolve from the very first iteration.
	if err := c.Register(context.Background(), fakeProvider{
		slug:   "seed",
		models: []adapter.Model{{ID: "seed/m0", Pricing: adapter.Pricing{Prompt: "0.000001", Completion: "0.000002"}}},
	}); err != nil {
		t.Fatalf("seed Register: %v", err)
	}

	const writers = 16
	var wg sync.WaitGroup

	// Writers hot-register distinct vendors concurrently (the runtime onboard path).
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			slug := fmt.Sprintf("hot%d", i)
			if err := c.Register(context.Background(), fakeProvider{
				slug:   slug,
				models: []adapter.Model{{ID: slug + "/model", Pricing: adapter.Pricing{Prompt: "0.000001", Completion: "0.000002"}}},
			}); err != nil {
				t.Errorf("hot Register %s: %v", slug, err)
			}
		}(i)
	}

	// Readers concurrently Route + list Models + snapshot PriceSource while writes land.
	for r := 0; r < writers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				c.Route("seed/m0")
				_ = c.Models()
				_ = c.PriceSource()
			}
		}()
	}
	wg.Wait()

	// Every hot-registered vendor is now routable in the same catalog instance (no restart).
	for i := 0; i < writers; i++ {
		id := fmt.Sprintf("hot%d/model", i)
		if _, vendor, _, ok := c.Route(id); !ok || vendor != fmt.Sprintf("hot%d", i) {
			t.Fatalf("hot-registered model %q not routable: ok=%v vendor=%q", id, ok, vendor)
		}
	}
	if got := len(c.Models()); got != writers+1 {
		t.Fatalf("Models() count = %d, want %d (seed + %d hot)", got, writers+1, writers)
	}
}

// TestTwoVendorsSameModelIDCoexist is the core of outcome A: two DIFFERENT vendors that
// register the SAME model id now produce two coexisting endpoints (distinct Keys), while
// Models() still shows exactly one canonical row and Route() stays single-route (first).
func TestTwoVendorsSameModelIDCoexist(t *testing.T) {
	c := catalog.New()
	a := fakeProvider{slug: "acme", models: []adapter.Model{{
		ID: "meta/llama", ContextLength: 8192,
		Pricing:             adapter.Pricing{Prompt: "0.000001", Completion: "0.000002"},
		SupportedParameters: []string{"temperature", "tools"},
	}}}
	b := fakeProvider{slug: "beta", models: []adapter.Model{{
		ID: "meta/llama", ContextLength: 16384,
		Pricing:             adapter.Pricing{Prompt: "0.000003", Completion: "0.000004"},
		SupportedParameters: []string{"temperature"},
	}}}
	if err := c.Register(context.Background(), a); err != nil {
		t.Fatalf("Register acme: %v", err)
	}
	if err := c.Register(context.Background(), b); err != nil {
		t.Fatalf("Register beta: %v", err)
	}

	eps, ok := c.Endpoints("meta/llama")
	if !ok || len(eps) != 2 {
		t.Fatalf("Endpoints(meta/llama) = %d endpoints (ok=%v), want 2", len(eps), ok)
	}
	if eps[0].Key != "acme|meta/llama" || eps[1].Key != "beta|meta/llama" {
		t.Fatalf("keys = %q,%q; want acme|meta/llama, beta|meta/llama", eps[0].Key, eps[1].Key)
	}
	if eps[0].Vendor != "acme" || eps[1].Vendor != "beta" {
		t.Fatalf("vendors = %q,%q; want acme, beta", eps[0].Vendor, eps[1].Vendor)
	}

	// Route stays single-route: the FIRST-registered endpoint (acme) serves it.
	_, vendor, model, ok := c.Route("meta/llama")
	if !ok || vendor != "acme" {
		t.Fatalf("Route(meta/llama) vendor=%q ok=%v; want acme", vendor, ok)
	}
	if model.ContextLength != 8192 {
		t.Fatalf("Route returned model ctx=%d; want first-registered 8192", model.ContextLength)
	}

	// Models() collapses coexisting endpoints to one canonical (first-registered) row.
	models := c.Models()
	if len(models) != 1 || models[0].ID != "meta/llama" || models[0].ContextLength != 8192 {
		t.Fatalf("Models() = %+v; want one canonical meta/llama ctx=8192", models)
	}

	if _, ok := c.Endpoints("nope/unknown"); ok {
		t.Fatal("Endpoints(unknown) unexpectedly found")
	}
}

// TestReRegisterSameKeyReplacesInPlace is outcome A idempotency: re-onboarding the SAME
// vendor|modelID UPDATES that endpoint (still 2, not 3), preserving the hot-register guarantee.
func TestReRegisterSameKeyReplacesInPlace(t *testing.T) {
	c := catalog.New()
	acmeV1 := fakeProvider{slug: "acme", models: []adapter.Model{{
		ID: "meta/llama", ContextLength: 8192,
		Pricing: adapter.Pricing{Prompt: "0.000001", Completion: "0.000002"},
	}}}
	beta := fakeProvider{slug: "beta", models: []adapter.Model{{
		ID: "meta/llama", ContextLength: 16384,
	}}}
	if err := c.Register(context.Background(), acmeV1); err != nil {
		t.Fatalf("Register acme v1: %v", err)
	}
	if err := c.Register(context.Background(), beta); err != nil {
		t.Fatalf("Register beta: %v", err)
	}

	// Re-onboard acme with an updated context length: same Key, must REPLACE in place.
	acmeV2 := fakeProvider{slug: "acme", models: []adapter.Model{{
		ID: "meta/llama", ContextLength: 32768,
		Pricing: adapter.Pricing{Prompt: "0.000009", Completion: "0.000002"},
	}}}
	if err := c.Register(context.Background(), acmeV2); err != nil {
		t.Fatalf("Register acme v2: %v", err)
	}

	eps, ok := c.Endpoints("meta/llama")
	if !ok || len(eps) != 2 {
		t.Fatalf("Endpoints after re-register = %d, want 2 (replace, not duplicate)", len(eps))
	}
	if eps[0].Key != "acme|meta/llama" || eps[0].ContextLength != 32768 {
		t.Fatalf("acme endpoint = key %q ctx %d; want updated in place ctx=32768", eps[0].Key, eps[0].ContextLength)
	}
	// canonical row is the FIRST registration's identity; re-register does not move it.
	if models := c.Models(); len(models) != 1 || models[0].ContextLength != 8192 {
		t.Fatalf("Models() canonical ctx = %v; want stable 8192 (first registration)", models)
	}
}

// TestBuildEndpointDerivesFacets pins the pure facet derivation in buildEndpoint via its
// observable output through Endpoints(): key, vendor, context length, supported-params set,
// list price, data policy, and the zero Health/Quantization until later epics fill them.
func TestBuildEndpointDerivesFacets(t *testing.T) {
	c := catalog.New()
	prov := fakeProvider{slug: "acme", models: []adapter.Model{{
		ID: "acme/large", ContextLength: 128000,
		Pricing:             adapter.Pricing{Prompt: "0.000003", Completion: "0.000015"},
		SupportedParameters: []string{"temperature", "tools", "response_format"},
	}}}
	if err := c.Register(context.Background(), prov); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eps, ok := c.Endpoints("acme/large")
	if !ok || len(eps) != 1 {
		t.Fatalf("Endpoints = %d, ok=%v; want 1", len(eps), ok)
	}
	e := eps[0]
	if e.Key != "acme|acme/large" || e.Vendor != "acme" {
		t.Fatalf("key/vendor = %q/%q", e.Key, e.Vendor)
	}
	if e.ContextLength != 128000 {
		t.Fatalf("ContextLength = %d, want 128000", e.ContextLength)
	}
	if len(e.SupportedParams) != 3 {
		t.Fatalf("SupportedParams size = %d, want 3", len(e.SupportedParams))
	}
	for _, want := range []string{"temperature", "tools", "response_format"} {
		if _, ok := e.SupportedParams[want]; !ok {
			t.Fatalf("SupportedParams missing %q: %v", want, e.SupportedParams)
		}
	}
	if e.Price.Prompt != "0.000003" || e.Price.Completion != "0.000015" {
		t.Fatalf("Price = %+v; want list price relayed verbatim", e.Price)
	}
	if e.Provider == nil {
		t.Fatal("endpoint Provider is nil")
	}
	// epic-#3 telemetry / outcome-B quant have no source yet: they stay zero.
	if e.Quantization != "" {
		t.Fatalf("Quantization = %q, want empty (no source until outcome B)", e.Quantization)
	}
	if e.Health.ThroughputTPS != nil || e.Health.LatencyP50MS != nil || e.Health.UptimePct != nil {
		t.Fatalf("Health should be zero until epic #3, got %+v", e.Health)
	}
}

// TestConcurrentRegisterAndEndpoints extends the -race proof to the new Endpoints() reader
// AND to coexisting endpoints on ONE shared model id (write appends/replaces to the same
// list a concurrent reader copies).
func TestConcurrentRegisterAndEndpoints(t *testing.T) {
	c := catalog.New()
	if err := c.Register(context.Background(), fakeProvider{
		slug:   "seed",
		models: []adapter.Model{{ID: "shared/model", ContextLength: 1}},
	}); err != nil {
		t.Fatalf("seed Register: %v", err)
	}

	const writers = 16
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// All writers target the SAME model id -> append/replace on one shared list.
			slug := fmt.Sprintf("hot%d", i)
			if err := c.Register(context.Background(), fakeProvider{
				slug:   slug,
				models: []adapter.Model{{ID: "shared/model", ContextLength: i + 2}},
			}); err != nil {
				t.Errorf("hot Register %s: %v", slug, err)
			}
		}(i)
	}
	for r := 0; r < writers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				c.Route("shared/model")
				_, _ = c.Endpoints("shared/model")
				_ = c.Models()
				_ = c.PriceSource()
			}
		}()
	}
	wg.Wait()

	eps, ok := c.Endpoints("shared/model")
	if !ok || len(eps) != writers+1 {
		t.Fatalf("Endpoints(shared/model) = %d, want %d (seed + %d hot vendors)", len(eps), writers+1, writers)
	}
	// Still ONE canonical row despite many coexisting endpoints.
	if got := len(c.Models()); got != 1 {
		t.Fatalf("Models() = %d rows, want 1 canonical", got)
	}
}

func TestListPriceToMeterPriceZeroesFreeAndMalformed(t *testing.T) {
	p := catalog.ListPriceToMeterPrice(adapter.Pricing{Prompt: "0", Completion: "", Request: "junk"})
	if p.InputPerMTok != 0 || p.OutputPerMTok != 0 {
		t.Fatalf("free/blank dimensions should be 0, got %+v", p)
	}
}

// TestCanonicalCoalescing proves the marketplace comparison surface: two vendors serving the SAME
// canonical model register as ONE catalog record with TWO endpoints (each its own vendor, price,
// and wire id). This is what makes GET /models/:author/:slug/endpoints show per-vendor cost, and
// what the federation lane's gap-fill/never-dearer guards key on (freerouter-45f + coalescing).
func TestCanonicalCoalescing(t *testing.T) {
	const canonID = "anthropic/claude-opus-4-8"
	deepinfra := fakeProvider{slug: "deepinfra", models: []adapter.Model{{
		ID: canonID, CanonicalSlug: canonID, Name: "Claude Opus 4.8",
		Egress:  "anthropic/claude-opus-4-8", // DeepInfra's wire id
		Pricing: adapter.Pricing{Prompt: "0.000005", Completion: "0.000025"},
	}}}
	bedrock := fakeProvider{slug: "bedrock", models: []adapter.Model{{
		ID: canonID, CanonicalSlug: canonID, Name: "Claude Opus 4.8",
		Egress:  "us.anthropic.claude-opus-4-8", // Bedrock's Converse modelId
		Pricing: adapter.Pricing{Prompt: "0.000005", Completion: "0.000025"},
	}}}

	c := catalog.New()
	for _, p := range []adapter.Provider{deepinfra, bedrock} {
		if err := c.Register(context.Background(), p); err != nil {
			t.Fatalf("register %s: %v", p.Descriptor().Slug, err)
		}
	}

	eps, ok := c.Endpoints(canonID)
	if !ok {
		t.Fatalf("no endpoints for canonical model %q — coalescing failed", canonID)
	}
	if len(eps) != 2 {
		t.Fatalf("got %d endpoints for %q, want 2 (deepinfra + bedrock coalesced)", len(eps), canonID)
	}
	byVendor := map[string]catalog.Endpoint{}
	for _, e := range eps {
		byVendor[e.Vendor] = e
	}
	if _, ok := byVendor["deepinfra"]; !ok {
		t.Error("deepinfra endpoint missing from the coalesced model")
	}
	if b, ok := byVendor["bedrock"]; !ok {
		t.Error("bedrock endpoint missing")
	} else if b.EgressModelID != "us.anthropic.claude-opus-4-8" {
		t.Errorf("bedrock endpoint wire id = %q, want the Converse modelId", b.EgressModelID)
	}
}
