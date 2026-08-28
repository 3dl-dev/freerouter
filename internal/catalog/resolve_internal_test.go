package catalog

// Internal (white-box) tests for the pure resolver (outcome B). They live in package catalog
// so they can drive the unexported filter/sort/variant/parse helpers directly and construct
// Endpoint fixtures in-place — the resolver is a pure function, so it is covered EXHAUSTIVELY
// here: every FILTER dimension, every SORT strategy, the seeded load-balance distribution,
// variant desugaring, and provider-prefs parsing.

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// ── fixture builders ────────────────────────────────────────────────────────────────

// perMTokStr renders a per-MILLION-token USD rate as the per-TOKEN decimal string the
// catalog stores (the inverse of perTokenToPerMTok), so fixtures read in clean $/M units.
func perMTokStr(perMTok float64) string {
	return fmt.Sprintf("%.12g", perMTok/1_000_000)
}

// epFix builds an Endpoint fixture with clean per-MTok prices and an explicit facet set.
func epFix(vendor, model string, promptPerMTok, complPerMTok float64) Endpoint {
	return Endpoint{
		Key:             vendor + "|" + model,
		Vendor:          vendor,
		Model:           adapter.Model{ID: model},
		Price:           adapter.Pricing{Prompt: perMTokStr(promptPerMTok), Completion: perMTokStr(complPerMTok)},
		SupportedParams: map[string]struct{}{},
	}
}

func withParams(e Endpoint, names ...string) Endpoint {
	e.SupportedParams = map[string]struct{}{}
	for _, n := range names {
		e.SupportedParams[n] = struct{}{}
	}
	return e
}

func withQuant(e Endpoint, q string) Endpoint              { e.Quantization = q; return e }
func withPolicy(e Endpoint, p adapter.DataPolicy) Endpoint { e.DataPolicy = p; return e }

func withHealth(e Endpoint, tps, latMS *float64) Endpoint {
	e.Health = adapter.EndpointHealth{ThroughputTPS: tps, LatencyP50MS: latMS}
	return e
}

func fptr(v float64) *float64 { return &v }

func vendors(eps []Endpoint) []string {
	out := make([]string, len(eps))
	for i, e := range eps {
		out[i] = e.Vendor
	}
	return out
}

// ── FILTER: one sub-test per dimension ──────────────────────────────────────────────

func TestFilterEndpoints(t *testing.T) {
	// a: cheap, zero-retention, no-train, quant fp16, params {temperature,tools}
	a := withQuant(withPolicy(withParams(epFix("a", "m", 1, 2), "temperature", "tools"),
		adapter.DataPolicy{Retention: "zero", TrainsOnPrompts: false}), "fp16")
	// b: pricey, 30-day retention, trains, quant fp8, params {temperature}
	b := withQuant(withPolicy(withParams(epFix("b", "m", 5, 10), "temperature"),
		adapter.DataPolicy{Retention: "30-days", TrainsOnPrompts: true}), "fp8")
	// c: mid, zero-retention, no-train, quant "" (UNKNOWN), params {temperature,tools,response_format}
	c := withQuant(withPolicy(withParams(epFix("c", "m", 3, 3), "temperature", "tools", "response_format"),
		adapter.DataPolicy{Retention: "zero", TrainsOnPrompts: false}), "")
	all := []Endpoint{a, b, c}

	cases := []struct {
		name   string
		prefs  ProviderPrefs
		params RequestedParams
		want   []string
	}{
		{"no-prefs keeps all", ProviderPrefs{}, RequestedParams{}, []string{"a", "b", "c"}},
		{"only single", ProviderPrefs{Only: []string{"a"}}, RequestedParams{}, []string{"a"}},
		{"only multi", ProviderPrefs{Only: []string{"a", "b"}}, RequestedParams{}, []string{"a", "b"}},
		{"only unknown drops all", ProviderPrefs{Only: []string{"zzz"}}, RequestedParams{}, []string{}},
		{"ignore one", ProviderPrefs{Ignore: []string{"b"}}, RequestedParams{}, []string{"a", "c"}},
		{"ignore beats presence", ProviderPrefs{Ignore: []string{"a", "b", "c"}}, RequestedParams{}, []string{}},
		{"require_parameters tools", ProviderPrefs{RequireParameters: true},
			RequestedParams{Names: set("tools")}, []string{"a", "c"}},
		{"require_parameters response_format", ProviderPrefs{RequireParameters: true},
			RequestedParams{Names: set("response_format")}, []string{"c"}},
		{"require_parameters empty keeps all", ProviderPrefs{RequireParameters: true},
			RequestedParams{Names: nil}, []string{"a", "b", "c"}},
		{"data_collection deny drops trainers", ProviderPrefs{DataCollection: "deny"}, RequestedParams{}, []string{"a", "c"}},
		{"data_collection allow keeps all", ProviderPrefs{DataCollection: "allow"}, RequestedParams{}, []string{"a", "b", "c"}},
		{"zdr keeps zero-retention", ProviderPrefs{ZDR: true}, RequestedParams{}, []string{"a", "c"}},
		{"quant fp16 excludes unknown", ProviderPrefs{Quantizations: []string{"fp16"}}, RequestedParams{}, []string{"a"}},
		{"quant fp16+fp8", ProviderPrefs{Quantizations: []string{"fp16", "fp8"}}, RequestedParams{}, []string{"a", "b"}},
		{"max_price prompt<=3", ProviderPrefs{MaxPrice: MaxPrice{Prompt: fptr(3)}}, RequestedParams{}, []string{"a", "c"}},
		{"max_price completion<=2", ProviderPrefs{MaxPrice: MaxPrice{Completion: fptr(2)}}, RequestedParams{}, []string{"a"}},
		{"combined only+maxprice", ProviderPrefs{Only: []string{"a", "c"}, MaxPrice: MaxPrice{Completion: fptr(2)}},
			RequestedParams{}, []string{"a"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := vendors(filterEndpoints(all, tc.prefs, tc.params))
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("filter %v = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

// max_price on the per-UNIT (request/image) dimensions compares raw USD, NOT per-MTok.
func TestFilterMaxPriceRequestAndImage(t *testing.T) {
	cheap := epFix("cheap", "m", 1, 1)
	cheap.Price.Request = "0.001"
	cheap.Price.Image = "0.002"
	pricey := epFix("pricey", "m", 1, 1)
	pricey.Price.Request = "0.05"
	pricey.Price.Image = "0.10"
	all := []Endpoint{cheap, pricey}

	if got := vendors(filterEndpoints(all, ProviderPrefs{MaxPrice: MaxPrice{Request: fptr(0.01)}}, RequestedParams{})); !reflect.DeepEqual(got, []string{"cheap"}) {
		t.Fatalf("max_price.request = %v, want [cheap]", got)
	}
	if got := vendors(filterEndpoints(all, ProviderPrefs{MaxPrice: MaxPrice{Image: fptr(0.05)}}, RequestedParams{})); !reflect.DeepEqual(got, []string{"cheap"}) {
		t.Fatalf("max_price.image = %v, want [cheap]", got)
	}
}

// ── SORT strategies ─────────────────────────────────────────────────────────────────

func TestSortOrderExactSequence(t *testing.T) {
	eps := []Endpoint{epFix("a", "m", 1, 1), epFix("b", "m", 1, 1), epFix("c", "m", 1, 1), epFix("d", "m", 1, 1)}
	// Order lists c,a,b (not d) -> exact c,a,b then unlisted d at the tail (stable).
	got := vendors(sortEndpoints(eps, ProviderPrefs{Order: []string{"c", "a", "b"}}, nil, time.Time{}))
	if !reflect.DeepEqual(got, []string{"c", "a", "b", "d"}) {
		t.Fatalf("order sort = %v, want [c a b d]", got)
	}
}

func TestSortPriceAscending(t *testing.T) {
	// completion prices: a=2, b=10, c=3 -> ascending a,c,b
	eps := []Endpoint{epFix("a", "m", 1, 2), epFix("b", "m", 1, 10), epFix("c", "m", 1, 3)}
	got := vendors(sortEndpoints(eps, ProviderPrefs{Sort: "price"}, nil, time.Time{}))
	if !reflect.DeepEqual(got, []string{"a", "c", "b"}) {
		t.Fatalf("price sort = %v, want [a c b]", got)
	}
}

func TestSortPriceTiebreakOnPrompt(t *testing.T) {
	// equal completion (5); tiebreak on prompt: a=2,b=1 -> b before a
	eps := []Endpoint{epFix("a", "m", 2, 5), epFix("b", "m", 1, 5)}
	got := vendors(sortEndpoints(eps, ProviderPrefs{Sort: "price"}, nil, time.Time{}))
	if !reflect.DeepEqual(got, []string{"b", "a"}) {
		t.Fatalf("price tiebreak = %v, want [b a]", got)
	}
}

func TestSortThroughputDescNilToTail(t *testing.T) {
	a := withHealth(epFix("a", "m", 1, 1), fptr(100), nil)
	b := withHealth(epFix("b", "m", 1, 1), nil, nil) // unknown -> tail
	c := withHealth(epFix("c", "m", 1, 1), fptr(50), nil)
	got := vendors(sortEndpoints([]Endpoint{a, b, c}, ProviderPrefs{Sort: "throughput"}, nil, time.Time{}))
	if !reflect.DeepEqual(got, []string{"a", "c", "b"}) {
		t.Fatalf("throughput sort = %v, want [a c b]", got)
	}
}

func TestSortLatencyAscNilToTail(t *testing.T) {
	a := withHealth(epFix("a", "m", 1, 1), nil, fptr(200))
	b := withHealth(epFix("b", "m", 1, 1), nil, nil) // unknown -> tail
	c := withHealth(epFix("c", "m", 1, 1), nil, fptr(50))
	got := vendors(sortEndpoints([]Endpoint{a, b, c}, ProviderPrefs{Sort: "latency"}, nil, time.Time{}))
	if !reflect.DeepEqual(got, []string{"c", "a", "b"}) {
		t.Fatalf("latency sort = %v, want [c a b]", got)
	}
}

// Default load-balance: inverse-square price weighting. A $1/M provider should be primary ~9×
// as often as a $3/M provider (weights 1 vs 1/9 -> 0.9 vs 0.1). Deterministic under a fixed seed.
func TestLoadBalanceDistribution(t *testing.T) {
	eps := []Endpoint{epFix("cheap", "m", 1, 1), epFix("pricey", "m", 1, 3)}
	rng := rand.New(rand.NewSource(42))
	const N = 40000
	counts := map[string]int{}
	for i := 0; i < N; i++ {
		out := loadBalance(append([]Endpoint(nil), eps...), rng, time.Time{})
		counts[out[0].Vendor]++
		// The non-primary tail must be ordered by weight descending (cheap has higher weight).
		if len(out) != 2 {
			t.Fatalf("load-balance produced %d endpoints, want 2", len(out))
		}
	}
	frac := float64(counts["cheap"]) / float64(N)
	if math.Abs(frac-0.9) > 0.02 {
		t.Fatalf("cheap primary fraction = %.3f, want ~0.90 (inverse-square)", frac)
	}
}

// Equal price -> ~50/50 primary, and the non-primary preserves registration order (stable-first).
func TestLoadBalanceEqualWeightsStable(t *testing.T) {
	eps := []Endpoint{epFix("a", "m", 1, 5), epFix("b", "m", 1, 5)}
	rng := rand.New(rand.NewSource(7))
	const N = 40000
	aPrimary := 0
	for i := 0; i < N; i++ {
		out := loadBalance(append([]Endpoint(nil), eps...), rng, time.Time{})
		if out[0].Vendor == "a" {
			aPrimary++
		}
	}
	frac := float64(aPrimary) / float64(N)
	if math.Abs(frac-0.5) > 0.02 {
		t.Fatalf("equal-weight primary fraction = %.3f, want ~0.5", frac)
	}
}

func TestLoadBalanceSingleEndpoint(t *testing.T) {
	eps := []Endpoint{epFix("solo", "m", 1, 1)}
	out := loadBalance(eps, rand.New(rand.NewSource(1)), time.Time{})
	if len(out) != 1 || out[0].Vendor != "solo" {
		t.Fatalf("single-endpoint load-balance = %v", vendors(out))
	}
}

// Free (zero-price) endpoints must not blow up the inverse-square weighting (no Inf/NaN).
func TestLoadBalanceFreeEndpointsFinite(t *testing.T) {
	eps := []Endpoint{epFix("f1", "m", 0, 0), epFix("f2", "m", 0, 0)}
	rng := rand.New(rand.NewSource(3))
	seen := map[string]int{}
	for i := 0; i < 2000; i++ {
		out := loadBalance(append([]Endpoint(nil), eps...), rng, time.Time{})
		if len(out) != 2 {
			t.Fatalf("free load-balance dropped endpoints: %v", vendors(out))
		}
		seen[out[0].Vendor]++
	}
	if seen["f1"] == 0 || seen["f2"] == 0 {
		t.Fatalf("free endpoints should both appear as primary: %v", seen)
	}
}

// ── VARIANTS ────────────────────────────────────────────────────────────────────────

func TestSplitVariant(t *testing.T) {
	cases := []struct {
		in       string
		wantBase string
		wantVars []string
	}{
		{"openai/gpt-4o", "openai/gpt-4o", nil},
		{"openai/gpt-4o:nitro", "openai/gpt-4o", []string{"nitro"}},
		{"openai/gpt-4o:floor", "openai/gpt-4o", []string{"floor"}},
		{"m:nitro:free", "m", []string{"nitro", "free"}},
	}
	for _, tc := range cases {
		base, vars := splitVariant(tc.in)
		if base != tc.wantBase || !reflect.DeepEqual(vars, tc.wantVars) {
			t.Fatalf("splitVariant(%q) = (%q,%v), want (%q,%v)", tc.in, base, vars, tc.wantBase, tc.wantVars)
		}
	}
}

func TestApplyVariants(t *testing.T) {
	if got := applyVariants(ProviderPrefs{}, []string{"nitro"}); got.Sort != "throughput" {
		t.Fatalf(":nitro Sort = %q, want throughput", got.Sort)
	}
	if got := applyVariants(ProviderPrefs{}, []string{"floor"}); got.Sort != "price" {
		t.Fatalf(":floor Sort = %q, want price", got.Sort)
	}
	free := applyVariants(ProviderPrefs{}, []string{"free"})
	if free.MaxPrice.Prompt == nil || *free.MaxPrice.Prompt != 0 || free.MaxPrice.Completion == nil || *free.MaxPrice.Completion != 0 {
		t.Fatalf(":free MaxPrice = %+v, want prompt/completion 0", free.MaxPrice)
	}
	// recognized passthrough variants change nothing and don't error.
	for _, v := range []string{"online", "thinking", "extended"} {
		if got := applyVariants(ProviderPrefs{Sort: "price"}, []string{v}); got.Sort != "price" {
			t.Fatalf("passthrough %q mutated prefs: %+v", v, got)
		}
	}
	// unknown variant is ignored (no panic, no change).
	if got := applyVariants(ProviderPrefs{Sort: "price"}, []string{"bogus"}); got.Sort != "price" {
		t.Fatalf("unknown variant mutated prefs: %+v", got)
	}
	// compose: nitro then free.
	combo := applyVariants(ProviderPrefs{}, []string{"nitro", "free"})
	if combo.Sort != "throughput" || combo.MaxPrice.Completion == nil {
		t.Fatalf("compose nitro+free = %+v", combo)
	}
	// input prefs are not mutated (MaxPrice pointers isolated).
	base := ProviderPrefs{}
	_ = applyVariants(base, []string{"free"})
	if base.MaxPrice.Prompt != nil {
		t.Fatal("applyVariants mutated the caller's prefs")
	}
}

// ── parseProviderPrefs ──────────────────────────────────────────────────────────────

func TestParseProviderPrefs(t *testing.T) {
	empty, err := parseProviderPrefs(nil)
	if err != nil || empty.AllowFallbacks != nil {
		t.Fatalf("nil provider = (%+v,%v), want zero prefs no error", empty, err)
	}

	raw := []byte(`{
		"order": ["openai","azure"],
		"only": ["openai"],
		"ignore": ["deepinfra"],
		"allow_fallbacks": false,
		"require_parameters": true,
		"data_collection": "deny",
		"zdr": true,
		"quantizations": ["fp16"],
		"sort": "price",
		"max_price": {"prompt": 1.5, "completion": 2, "request": 0.01, "image": 0.2}
	}`)
	p, err := parseProviderPrefs(raw)
	if err != nil {
		t.Fatalf("parse valid prefs: %v", err)
	}
	if !reflect.DeepEqual(p.Order, []string{"openai", "azure"}) || !reflect.DeepEqual(p.Only, []string{"openai"}) ||
		!reflect.DeepEqual(p.Ignore, []string{"deepinfra"}) {
		t.Fatalf("order/only/ignore = %+v", p)
	}
	if p.AllowFallbacks == nil || *p.AllowFallbacks != false {
		t.Fatalf("allow_fallbacks = %v, want false", p.AllowFallbacks)
	}
	if !p.RequireParameters || p.DataCollection != "deny" || !p.ZDR || p.Sort != "price" {
		t.Fatalf("scalar prefs = %+v", p)
	}
	if !reflect.DeepEqual(p.Quantizations, []string{"fp16"}) {
		t.Fatalf("quantizations = %v", p.Quantizations)
	}
	if p.MaxPrice.Prompt == nil || *p.MaxPrice.Prompt != 1.5 || p.MaxPrice.Completion == nil || *p.MaxPrice.Completion != 2 ||
		p.MaxPrice.Request == nil || *p.MaxPrice.Request != 0.01 || p.MaxPrice.Image == nil || *p.MaxPrice.Image != 0.2 {
		t.Fatalf("max_price = %+v", p.MaxPrice)
	}

	// allow_fallbacks omitted -> nil (defaults to true at resolve time).
	partial, err := parseProviderPrefs([]byte(`{"sort":"throughput"}`))
	if err != nil || partial.AllowFallbacks != nil || partial.Sort != "throughput" {
		t.Fatalf("partial parse = (%+v,%v)", partial, err)
	}

	// malformed JSON -> error (caller maps to 400).
	if _, err := parseProviderPrefs([]byte(`{"order": [`)); err == nil {
		t.Fatal("malformed provider JSON should error")
	}
}

// set is a tiny helper mirroring RequestedParams.Names construction.
func set(names ...string) map[string]struct{} {
	s := map[string]struct{}{}
	for _, n := range names {
		s[n] = struct{}{}
	}
	return s
}

// ── Resolve end-to-end (through Register + the catalog) ──────────────────────────────

// resolveFake is a fixture provider carrying a data policy so Resolve exercises the full
// buildEndpoint → filter path.
type resolveFake struct {
	slug   string
	policy adapter.DataPolicy
	models []adapter.Model
}

func (p resolveFake) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{Slug: p.slug, DataPolicy: p.policy}
}
func (p resolveFake) Models(context.Context) ([]adapter.Model, error) { return p.models, nil }
func (p resolveFake) Chat(context.Context, adapter.ChatRequest) (adapter.ChatResponse, error) {
	return adapter.ChatResponse{}, nil
}
func (p resolveFake) ChatStream(context.Context, adapter.ChatRequest, func(adapter.ChatChunk) error) error {
	return nil
}

func mustRegister(t *testing.T, c *Catalog, slug string, m adapter.Model) {
	t.Helper()
	if err := c.Register(context.Background(), resolveFake{slug: slug, models: []adapter.Model{m}}); err != nil {
		t.Fatalf("Register %s: %v", slug, err)
	}
}

// peerFake is resolveFake plus the settlement-mode/chain fields a federated peer's descriptor
// carries (internal/peer/ad.go's ToDescriptorSubmission threads ad.SettlementMode/ad.ChainID
// onto exactly these ProviderDescriptor fields) — used to build federation routing-safety
// (freerouter-d9d) test fixtures that go through the REAL Register -> buildEndpoint -> Resolve
// path, not a hand-built Endpoint.
type peerFake struct {
	slug    string
	mode    string
	chainID string
	models  []adapter.Model
}

func (p peerFake) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{Slug: p.slug, SettlementMode: p.mode, SettlementChainID: p.chainID}
}
func (p peerFake) Models(context.Context) ([]adapter.Model, error) { return p.models, nil }
func (p peerFake) Chat(context.Context, adapter.ChatRequest) (adapter.ChatResponse, error) {
	return adapter.ChatResponse{}, nil
}
func (p peerFake) ChatStream(context.Context, adapter.ChatRequest, func(adapter.ChatChunk) error) error {
	return nil
}

// mustRegisterPeer registers a federated-peer vendor (slug MUST start with peerVendorPrefix,
// mirroring internal/peer.VendorSlug) carrying the given settlement mode+chain, through the
// real Register path.
func mustRegisterPeer(t *testing.T, c *Catalog, slug, mode, chainID string, m adapter.Model) {
	t.Helper()
	if !isPeerVendor(slug) {
		t.Fatalf("mustRegisterPeer: slug %q does not start with %q", slug, peerVendorPrefix)
	}
	if err := c.Register(context.Background(), peerFake{slug: slug, mode: mode, chainID: chainID, models: []adapter.Model{m}}); err != nil {
		t.Fatalf("Register peer %s: %v", slug, err)
	}
}

func seed(v int64) *int64 { return &v }

func TestResolveEmptyIsError(t *testing.T) {
	c := New()
	if _, err := c.Resolve(RouteSpec{Models: []string{"nope/unknown"}, Seed: seed(1)}); err != ErrNoEndpoints {
		t.Fatalf("unknown model err = %v, want ErrNoEndpoints", err)
	}
	// all-filtered-out is also empty -> error.
	mustRegister(t, c, "a", adapter.Model{ID: "x/m", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(1)}})
	_, err := c.Resolve(RouteSpec{Models: []string{"x/m"}, Prefs: ProviderPrefs{Only: []string{"nobody"}}, Seed: seed(1)})
	if err != ErrNoEndpoints {
		t.Fatalf("all-filtered err = %v, want ErrNoEndpoints", err)
	}
}

func TestResolveModelPartitionOrdering(t *testing.T) {
	c := New()
	// model p1 served by two vendors; model p2 by one. Fallback list [p1, p2] -> p1's
	// endpoints (sorted) come before p2's.
	mustRegister(t, c, "a", adapter.Model{ID: "p1", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(3)}})
	mustRegister(t, c, "b", adapter.Model{ID: "p1", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(1)}})
	mustRegister(t, c, "z", adapter.Model{ID: "p2", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(1)}})

	res, err := c.Resolve(RouteSpec{
		Models: []string{"p1", "p2"},
		Prefs:  ProviderPrefs{Sort: "price"}, // deterministic within p1: b(1) before a(3)
		Seed:   seed(1),
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got := vendors(res.Candidates); !reflect.DeepEqual(got, []string{"b", "a", "z"}) {
		t.Fatalf("partition order = %v, want [b a z] (p1 sorted, then p2)", got)
	}
	if res.ModelForID != "p1" {
		t.Fatalf("ModelForID = %q, want p1 (first candidate's model)", res.ModelForID)
	}
}

func TestResolveAllowFallbacksFalseCutoff(t *testing.T) {
	c := New()
	mustRegister(t, c, "a", adapter.Model{ID: "p1", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(1)}})
	mustRegister(t, c, "z", adapter.Model{ID: "p2", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(1)}})
	no := false
	res, err := c.Resolve(RouteSpec{
		Models: []string{"p1", "p2"},
		Prefs:  ProviderPrefs{AllowFallbacks: &no, Sort: "price"},
		Seed:   seed(1),
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	// p1 yields >=1 -> stop; p2 must NOT appear.
	if got := vendors(res.Candidates); !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("allow_fallbacks=false = %v, want [a] (no p2)", got)
	}
}

func TestResolveAllowFallbacksFalseSkipsEmptyFirstModel(t *testing.T) {
	c := New()
	// p1 exists but is filtered out (Only excludes it); p2 remains. Even with fallbacks off,
	// resolution continues past a model that yields ZERO, stopping at the first non-empty.
	mustRegister(t, c, "a", adapter.Model{ID: "p1", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(1)}})
	mustRegister(t, c, "keep", adapter.Model{ID: "p2", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(1)}})
	no := false
	res, err := c.Resolve(RouteSpec{
		Models: []string{"p1", "p2"},
		Prefs:  ProviderPrefs{AllowFallbacks: &no, Only: []string{"keep"}, Sort: "price"},
		Seed:   seed(1),
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got := vendors(res.Candidates); !reflect.DeepEqual(got, []string{"keep"}) {
		t.Fatalf("cutoff-with-empty-first = %v, want [keep]", got)
	}
}

func TestResolveVariantFloorSortsByPrice(t *testing.T) {
	c := New()
	mustRegister(t, c, "a", adapter.Model{ID: "m", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(9)}})
	mustRegister(t, c, "b", adapter.Model{ID: "m", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(2)}})
	res, err := c.Resolve(RouteSpec{Models: []string{"m:floor"}, Seed: seed(1)})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got := vendors(res.Candidates); !reflect.DeepEqual(got, []string{"b", "a"}) {
		t.Fatalf(":floor = %v, want [b a] (cheapest first)", got)
	}
}

func TestResolveVariantFreeFiltersZeroPrice(t *testing.T) {
	c := New()
	mustRegister(t, c, "paid", adapter.Model{ID: "m", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(1)}})
	mustRegister(t, c, "free", adapter.Model{ID: "m", Pricing: adapter.Pricing{Prompt: "0", Completion: "0"}})
	res, err := c.Resolve(RouteSpec{Models: []string{"m:free"}, Seed: seed(1)})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got := vendors(res.Candidates); !reflect.DeepEqual(got, []string{"free"}) {
		t.Fatalf(":free = %v, want [free] (zero-price only)", got)
	}
}

func TestResolvePassthroughVariantDoesNotError(t *testing.T) {
	c := New()
	mustRegister(t, c, "a", adapter.Model{ID: "m", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(1)}})
	for _, v := range []string{"online", "thinking", "extended"} {
		res, err := c.Resolve(RouteSpec{Models: []string{"m:" + v}, Seed: seed(1)})
		if err != nil {
			t.Fatalf(":%s errored: %v", v, err)
		}
		if got := vendors(res.Candidates); !reflect.DeepEqual(got, []string{"a"}) {
			t.Fatalf(":%s = %v, want [a] (passthrough)", v, got)
		}
	}
}

func TestResolveDeterministicUnderSeed(t *testing.T) {
	c := New()
	mustRegister(t, c, "a", adapter.Model{ID: "m", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(1)}})
	mustRegister(t, c, "b", adapter.Model{ID: "m", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(3)}})
	mustRegister(t, c, "d", adapter.Model{ID: "m", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(5)}})
	spec := RouteSpec{Models: []string{"m"}, Seed: seed(12345), Now: time.Unix(0, 0)}
	first, err := c.Resolve(spec)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	for i := 0; i < 20; i++ {
		got, err := c.Resolve(spec)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if !reflect.DeepEqual(vendors(got.Candidates), vendors(first.Candidates)) {
			t.Fatalf("same seed produced different order: %v vs %v", vendors(got.Candidates), vendors(first.Candidates))
		}
	}
}

// ── freerouter-d9d ROUTING SAFETY: federation predicates, through the REAL Resolve path ────
//
// Every scenario below is hand-specified BEFORE looking at what the resolver does: the local/
// peer endpoints and their prices are picked so the outcome is unambiguous by inspection, and
// each reject case is paired with a mutation (higher peer price, cross-mode chain, local
// coverage present) that we independently know would flip a naive price-only resolver's
// choice — so a passing test is not vacuously true. self_veracity in the final report records
// the guard-disabled run that confirms each reject test actually depends on its guard.

const (
	fedLocalMode  = "usdc-eip3009"
	fedLocalChain = "base-sepolia:84532"
)

// TestGapFillOnly_RejectsPeerWhenLocalHeld: the operator holds "shared/model" LOCALLY (vendor
// "acme", $10/MTok completion) AND a peer advertises the same model far cheaper (vendor
// "peer:cheap", $1/MTok). By hand: a plain price-sort resolver would put the peer FIRST (it is
// 10x cheaper) — GAP-FILL ONLY must override that and keep the peer out entirely, because the
// model is not a gap.
func TestGapFillOnly_RejectsPeerWhenLocalHeld(t *testing.T) {
	c := New()
	c.SetLocalSettlement(fedLocalMode, fedLocalChain)
	mustRegister(t, c, "acme", adapter.Model{ID: "shared/model", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(10)}})
	mustRegisterPeer(t, c, "peer:cheap", fedLocalMode, fedLocalChain, adapter.Model{ID: "shared/model", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(1)}})

	res, err := c.Resolve(RouteSpec{Models: []string{"shared/model"}, Prefs: ProviderPrefs{Sort: "price"}, Seed: seed(1)})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got := vendors(res.Candidates); !reflect.DeepEqual(got, []string{"acme"}) {
		t.Fatalf("candidates = %v, want [acme] (peer must be excluded: model is held locally, not a gap)", got)
	}
}

// TestGapFillOnly_AllowsPeerWhenNoLocal: "gap/model" is held by NO local vendor, only by a
// mode-matching peer. By hand: there is nothing local to prefer, so the peer must be selected —
// this is the genuine gap-fill case GAP-FILL ONLY exists to permit, not just restrict.
func TestGapFillOnly_AllowsPeerWhenNoLocal(t *testing.T) {
	c := New()
	c.SetLocalSettlement(fedLocalMode, fedLocalChain)
	mustRegisterPeer(t, c, "peer:only", fedLocalMode, fedLocalChain, adapter.Model{ID: "gap/model", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(1)}})

	res, err := c.Resolve(RouteSpec{Models: []string{"gap/model"}, Seed: seed(1)})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got := vendors(res.Candidates); !reflect.DeepEqual(got, []string{"peer:only"}) {
		t.Fatalf("candidates = %v, want [peer:only] (a genuine gap must federate)", got)
	}
}

// TestNeverDearer_RejectsPricierPeer: the request lists a gap model (peer-only, $100/MTok) then
// a fallback model the operator holds locally at $1/MTok. By hand: without NEVER-DEARER, model
// partition ordering puts the gap model's candidate FIRST regardless of price (candidates =
// [peer:pricey, acme] — routing.go would try the $100 peer before ever reaching the $1 local
// fallback). NEVER-DEARER must drop the $100 peer because a $1 direct option is available
// elsewhere in this very resolution, leaving only the local fallback.
func TestNeverDearer_RejectsPricierPeer(t *testing.T) {
	c := New()
	c.SetLocalSettlement(fedLocalMode, fedLocalChain)
	mustRegisterPeer(t, c, "peer:pricey", fedLocalMode, fedLocalChain, adapter.Model{ID: "gap/model", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(100)}})
	mustRegister(t, c, "acme", adapter.Model{ID: "local/model", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(1)}})

	res, err := c.Resolve(RouteSpec{Models: []string{"gap/model", "local/model"}, Seed: seed(1)})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got := vendors(res.Candidates); !reflect.DeepEqual(got, []string{"acme"}) {
		t.Fatalf("candidates = %v, want [acme] ($100 peer is dearer than the $1 direct fallback and must be dropped)", got)
	}
}

// TestNeverDearer_AllowsAcceptablePeerPrice: identical shape, but the gap peer is CHEAPER
// ($0.5/MTok) than the local fallback ($1/MTok). By hand: nothing forbids this — the peer beats
// the buyer's next-best option, so it must survive and lead (model partition order puts the
// primary model's candidates first).
func TestNeverDearer_AllowsAcceptablePeerPrice(t *testing.T) {
	c := New()
	c.SetLocalSettlement(fedLocalMode, fedLocalChain)
	mustRegisterPeer(t, c, "peer:cheap", fedLocalMode, fedLocalChain, adapter.Model{ID: "gap/model", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(0.5)}})
	mustRegister(t, c, "acme", adapter.Model{ID: "local/model", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(1)}})

	res, err := c.Resolve(RouteSpec{Models: []string{"gap/model", "local/model"}, Seed: seed(1)})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got := vendors(res.Candidates); !reflect.DeepEqual(got, []string{"peer:cheap", "acme"}) {
		t.Fatalf("candidates = %v, want [peer:cheap acme] (peer undercuts the direct fallback, so it must lead)", got)
	}
}

// TestCrossModeRefusal_RejectsMismatch: this instance is configured for base-sepolia
// testnet-settlement; the only source for "gap/model3" is a peer advertising base-MAINNET. By
// hand: there is no local alternative, so absent the guard the peer would be the only, and
// therefore selected, candidate. CROSS-MODE REFUSAL must drop it anyway, leaving no route.
func TestCrossModeRefusal_RejectsMismatch(t *testing.T) {
	c := New()
	c.SetLocalSettlement(fedLocalMode, fedLocalChain)
	mustRegisterPeer(t, c, "peer:wrongchain", fedLocalMode, "base-mainnet:8453", adapter.Model{ID: "gap/model3", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(1)}})

	_, err := c.Resolve(RouteSpec{Models: []string{"gap/model3"}, Seed: seed(1)})
	if err != ErrNoEndpoints {
		t.Fatalf("Resolve err = %v, want ErrNoEndpoints (cross-mode peer must never route)", err)
	}
}

// TestCrossModeRefusal_AllowsMatchingMode: same shape, but the peer advertises the EXACT local
// mode+chain. By hand: nothing distinguishes this peer from any other gap-fill peer, so it must
// route normally.
func TestCrossModeRefusal_AllowsMatchingMode(t *testing.T) {
	c := New()
	c.SetLocalSettlement(fedLocalMode, fedLocalChain)
	mustRegisterPeer(t, c, "peer:rightchain", fedLocalMode, fedLocalChain, adapter.Model{ID: "gap/model4", Pricing: adapter.Pricing{Prompt: perMTokStr(1), Completion: perMTokStr(1)}})

	res, err := c.Resolve(RouteSpec{Models: []string{"gap/model4"}, Seed: seed(1)})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got := vendors(res.Candidates); !reflect.DeepEqual(got, []string{"peer:rightchain"}) {
		t.Fatalf("candidates = %v, want [peer:rightchain] (mode+chain match: must route)", got)
	}
}
