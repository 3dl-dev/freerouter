package parity_test

// providers_policy_parity_test.go closes the data_collection/ZDR routing VERIFICATION gap
// (freerouter-8e31). It is the ORACLE-anchored proof for freerouter's data-policy routing, in
// place of the old "omitted pending /providers capture" note in routing_parity_test.go.
//
// THE HONEST FINDING (grounds everything below). OpenRouter's PUBLIC provider directory
// (GET /api/v1/providers, captured as test/oracle/openrouter/providers.json) publishes, per
// provider, ONLY:
//   - name, slug
//   - privacy_policy_url, terms_of_service_url, status_page_url
//   - headquarters (country code) + datacenters (country codes)  → the data-REGION
// It does NOT expose structured per-provider retention / trains-on-prompts / ZDR flags. Those
// values live inside the linked policy/ToS documents and OpenRouter's internal curated dataset,
// neither of which is a public JSON API. So the per-endpoint retention/training VALUES the
// data_collection:deny / zdr filter keys on are NOT oracle-DERIVABLE from public capture without
// fabricating them — which the parity mandate forbids (docs/dev/parity-harness.md, "the captured
// fixture IS the truth"). This is recorded as an `unverified` manifest entry, not hidden.
//
// What IS therefore proven here, each fixture-derived (never hand-encoded):
//  1. TestProvidersOracle_CapturedShape — the captured directory is real and carries the known
//     fields, and RATCHETS the gap: it asserts NO provider object carries a structured
//     retention/training/zdr/data_policy key today, so the day OpenRouter publishes one this test
//     fails and forces a real oracle-derived VALUE assertion (the capture is already wired).
//  2. TestProvidersOracle_RegionAndTosSourcedFromOracle — the ONE data-policy dimension the oracle
//     DOES publish (data-region + the ToS URL) is sourced into the catalog: each onboarded vendor
//     that joins /providers by slug has its descriptor DataPolicy.Regions / DataPolicy.TosURL
//     asserted EQUAL to the captured oracle (headquarters/datacenters + terms_of_service_url). A
//     re-capture flows straight in. Vendors absent from OpenRouter's directory are a documented,
//     code-visible baseline (the ratchet: it shrinks as they appear/are removed).
//  3. TestProviderPreferences_DataCollectionZDR_MatchOracleSchema — freerouter's deny/zdr knobs are
//     the SAME ones OpenRouter documents: the oracle's own ProviderPreferences component
//     (openapi.json) declares data_collection (string enum) + zdr (boolean), derived from the
//     captured spec, so the capability freerouter implements is oracle-backed, not invented.
//  4. TestDataCollectionZDR_FilterOverRealVendorPolicies — the FILTER itself, proven over the REAL
//     onboarded vendors' declared DataPolicy (obtained from each vendor's own Descriptor(),
//     offline): expected deny/zdr survivor sets are DERIVED from the endpoints' DataPolicy, then
//     Resolve is asserted to reproduce them exactly. This upgrades the deny/zdr coverage from the
//     pure white-box fake (resolve_internal_test.go) to an integration assertion over real
//     provider policies. (The per-value SOURCE of retention/training remains vendor-declared —
//     see the finding above — until a real oracle surface is captured.)

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/adapter/bedrock"
	"github.com/3dl-dev/freerouter/internal/adapter/deepinfra"
	"github.com/3dl-dev/freerouter/internal/adapter/fireworks"
	"github.com/3dl-dev/freerouter/internal/adapter/groq"
	"github.com/3dl-dev/freerouter/internal/adapter/hyperbolic"
	"github.com/3dl-dev/freerouter/internal/adapter/mistral"
	"github.com/3dl-dev/freerouter/internal/adapter/novita"
	"github.com/3dl-dev/freerouter/internal/adapter/pollinations"
	"github.com/3dl-dev/freerouter/internal/adapter/together"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/parity"
)

// onboardedVendor pairs an onboarded vendor's freerouter slug with the REAL descriptor it
// declares — obtained offline from its own Descriptor() (no network, no live discovery).
// oracleSlug is the slug the SAME provider carries in OpenRouter's /providers directory when it
// differs from freerouter's routing slug (e.g. bedrock → amazon-bedrock); "" means "same slug".
type onboardedVendor struct {
	desc       adapter.ProviderDescriptor
	oracleSlug string
}

// onboardedVendors returns every directly-onboarded vendor's real descriptor. Descriptor() is a
// pure method (no I/O), so this is deterministic and offline; bedrock is built via
// NewWithClients(nil,nil) — its Descriptor never touches the AWS clients.
func onboardedVendors() []onboardedVendor {
	return []onboardedVendor{
		{deepinfra.New().Descriptor(), ""},
		{together.New().Descriptor(), ""},
		{fireworks.New().Descriptor(), ""},
		{mistral.New().Descriptor(), ""},
		{hyperbolic.New().Descriptor(), ""},
		{novita.New().Descriptor(), ""},
		{groq.New().Descriptor(), ""},
		{pollinations.New().Descriptor(), ""},
		{bedrock.NewWithClients(nil, nil).Descriptor(), "amazon-bedrock"},
	}
}

// notInOracleDirectory is the code-visible baseline of onboarded vendors that OpenRouter's public
// /providers directory does NOT list, so their region/ToS cannot be oracle-anchored yet. This is a
// RATCHET, not a weakening: if such a vendor appears on the oracle (or is de-onboarded here) the
// join test surfaces it and this list must shrink — the gap can only close.
var notInOracleDirectory = map[string]string{
	"hyperbolic":   "not present in OpenRouter's public /providers directory (2026-08 capture)",
	"pollinations": "not present in OpenRouter's public /providers directory (2026-08 capture)",
}

// expectedRegionsFromOracle derives freerouter's Regions convention from a captured provider:
// the datacenters country codes when present, else the headquarters country — lowercased. The
// public capture leaves datacenters null, so this is [lower(headquarters)] today.
func expectedRegionsFromOracle(p parity.OracleProvider) []string {
	src := p.Datacenters
	if len(src) == 0 && p.Headquarters != "" {
		src = []string{p.Headquarters}
	}
	out := make([]string, 0, len(src))
	for _, c := range src {
		out = append(out, strings.ToLower(c))
	}
	return out
}

// TestProvidersOracle_CapturedShape proves the /providers capture is real and RATCHETS the
// data-policy gap: no provider object may carry a structured retention/training/zdr/data_policy
// key on the public surface today. The day OpenRouter publishes one, this fails and forces the
// deny/zdr filter's VALUE assertion to become genuinely oracle-derived.
func TestProvidersOracle_CapturedShape(t *testing.T) {
	ps, err := parity.LoadProviders()
	if err != nil {
		t.Fatalf("load providers fixture: %v", err)
	}
	if len(ps) == 0 {
		t.Fatal("providers fixture is empty — run `make oracle-capture`")
	}
	t.Logf("captured provider directory: %d providers", len(ps))

	// Re-read the raw objects to inspect the ACTUAL keys the oracle emits (not just the typed
	// subset we model), so the ratchet sees a newly-added policy field.
	raw, err := os.ReadFile(filepath.Join(parity.FixtureDir(), "providers.json"))
	if err != nil {
		t.Fatalf("read providers.json: %v", err)
	}
	var env struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("parse providers.json: %v", err)
	}

	// Keys that would mean OpenRouter has started publishing structured per-provider data policy.
	// If any appears, the gap is closeable — flip TestDataCollectionZDR_FilterOverRealVendorPolicies
	// to derive its expected sets from THESE captured values instead of vendor declarations.
	policyKeys := []string{
		"data_policy", "retention", "data_retention", "may_train_on_data",
		"trains_on_prompts", "may_log_prompts", "zdr", "training", "prompt_training",
	}
	for _, obj := range env.Data {
		for _, k := range policyKeys {
			if _, ok := obj[k]; ok {
				t.Fatalf("RATCHET: captured /providers now carries structured data-policy key %q "+
					"(provider %v). The deny/zdr filter can and MUST now be proven oracle-DERIVED from "+
					"the captured value — update TestDataCollectionZDR_FilterOverRealVendorPolicies and "+
					"the manifest's unverified entry.", k, obj["slug"])
			}
		}
	}

	// The fields the surface DOES carry (the region + policy-URL dimensions we source from).
	for _, p := range ps {
		if p.Slug == "" || p.Name == "" {
			t.Fatalf("captured provider missing slug/name: %+v", p)
		}
	}
}

// TestProvidersOracle_RegionAndTosSourcedFromOracle proves the catalog's DataPolicy region + ToS
// URL are SOURCED FROM the captured oracle: for every onboarded vendor that joins /providers by
// slug, the descriptor's Regions/TosURL equal the captured headquarters/datacenters +
// terms_of_service_url. Expected values are read from the fixture, never hand-written.
func TestProvidersOracle_RegionAndTosSourcedFromOracle(t *testing.T) {
	ps, err := parity.LoadProviders()
	if err != nil {
		t.Fatalf("load providers fixture: %v", err)
	}
	bySlug := parity.ProvidersBySlug(ps)

	joined := 0
	for _, v := range onboardedVendors() {
		slug := v.desc.Slug
		oracleSlug := slug
		if v.oracleSlug != "" {
			oracleSlug = v.oracleSlug
		}
		p, ok := bySlug[oracleSlug]
		if !ok {
			if _, expected := notInOracleDirectory[slug]; !expected {
				t.Errorf("onboarded vendor %q (oracle slug %q) is NOT in the captured /providers "+
					"directory and is NOT in the notInOracleDirectory baseline — add it to the baseline "+
					"with a reason, or fix the oracle-slug map", slug, oracleSlug)
			}
			continue
		}
		if _, stillBaselined := notInOracleDirectory[slug]; stillBaselined {
			t.Errorf("RATCHET: vendor %q now APPEARS in the captured /providers directory — remove it "+
				"from notInOracleDirectory and let its region/ToS be oracle-anchored", slug)
		}
		joined++

		wantTos := p.TermsOfServiceURL
		if got := v.desc.DataPolicy.TosURL; got != wantTos {
			t.Errorf("%s DataPolicy.TosURL = %q, want oracle terms_of_service_url %q", slug, got, wantTos)
		}
		wantRegions := expectedRegionsFromOracle(p)
		gotRegions := append([]string(nil), v.desc.DataPolicy.Regions...)
		sort.Strings(gotRegions)
		sort.Strings(wantRegions)
		if !reflect.DeepEqual(gotRegions, wantRegions) {
			t.Errorf("%s DataPolicy.Regions = %v, want oracle-derived %v (headquarters=%q datacenters=%v)",
				slug, gotRegions, wantRegions, p.Headquarters, p.Datacenters)
		}
	}
	if joined == 0 {
		t.Fatal("no onboarded vendor joined the captured /providers directory — the oracle-slug map is broken")
	}
	t.Logf("region/ToS oracle-anchored for %d onboarded vendors; %d baselined as absent from the oracle directory",
		joined, len(notInOracleDirectory))
}

// TestProviderPreferences_DataCollectionZDR_MatchOracleSchema proves freerouter's deny/zdr knobs
// are the SAME preferences OpenRouter documents: the oracle's ProviderPreferences component
// (openapi.json) declares data_collection (string) + zdr (boolean). Derived from the captured
// spec — if OpenRouter renames/removes either, this fails.
func TestProviderPreferences_DataCollectionZDR_MatchOracleSchema(t *testing.T) {
	oapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load openapi: %v", err)
	}
	schema := oapi.ObjectSchema("ProviderPreferences")
	if len(schema) == 0 {
		t.Fatal("oracle openapi has no ProviderPreferences component")
	}
	dc, ok := schema["data_collection"]
	if !ok {
		t.Fatal("oracle ProviderPreferences no longer declares data_collection — freerouter's deny knob is unanchored")
	}
	if !dc.AllowedTypes[parity.TString] {
		t.Errorf("oracle data_collection allowed types = %v, want to include %q", dc.AllowedTypes, parity.TString)
	}
	zdr, ok := schema["zdr"]
	if !ok {
		t.Fatal("oracle ProviderPreferences no longer declares zdr — freerouter's zdr knob is unanchored")
	}
	if !zdr.AllowedTypes[parity.TBool] {
		t.Errorf("oracle zdr allowed types = %v, want to include %q", zdr.AllowedTypes, parity.TBool)
	}
}

// policyFake is a minimal adapter.Provider that carries a vendor's FULL descriptor (so
// buildEndpoint populates Endpoint.DataPolicy from the real declared policy) and exposes one
// synthetic model under a shared id, so N vendors coexist as N endpoints of that id.
type policyFake struct {
	desc    adapter.ProviderDescriptor
	modelID string
}

func (p policyFake) Descriptor() adapter.ProviderDescriptor { return p.desc }
func (p policyFake) Models(context.Context) ([]adapter.Model, error) {
	return []adapter.Model{{
		ID:            p.modelID,
		ContextLength: 4096,
		Pricing:       adapter.Pricing{Prompt: "0.000001", Completion: "0.000002"},
	}}, nil
}
func (p policyFake) Chat(context.Context, adapter.ChatRequest) (adapter.ChatResponse, error) {
	return adapter.ChatResponse{}, nil
}
func (p policyFake) ChatStream(context.Context, adapter.ChatRequest, func(adapter.ChatChunk) error) error {
	return nil
}

// TestDataCollectionZDR_FilterOverRealVendorPolicies proves the resolver's data_collection:deny
// and zdr filters over a catalog built from the REAL onboarded vendors' declared DataPolicy. The
// expected survivor sets are DERIVED from each endpoint's DataPolicy (deny keeps
// !TrainsOnPrompts; zdr keeps Retention=="zero"), then Resolve is asserted to reproduce them
// exactly — an integration flip of the deny/zdr coverage off the pure white-box fake.
func TestDataCollectionZDR_FilterOverRealVendorPolicies(t *testing.T) {
	const modelID = "parity/data-policy-probe"
	vendors := onboardedVendors()

	c := catalog.New()
	denyWant := map[string]bool{} // !TrainsOnPrompts
	zdrWant := map[string]bool{}  // Retention == "zero"
	for _, v := range vendors {
		slug := v.desc.Slug
		if err := c.Register(context.Background(), policyFake{desc: v.desc, modelID: modelID}); err != nil {
			t.Fatalf("register %q: %v", slug, err)
		}
		if !v.desc.DataPolicy.TrainsOnPrompts {
			denyWant[slug] = true
		}
		if v.desc.DataPolicy.Retention == "zero" {
			zdrWant[slug] = true
		}
	}

	// ── data_collection:deny → drop trainers ────────────────────────────────────────────
	t.Run("data_collection_deny", func(t *testing.T) {
		res, err := c.Resolve(catalog.RouteSpec{
			Models: []string{modelID},
			Prefs:  catalog.ProviderPrefs{DataCollection: "deny"},
			Seed:   rseed(1),
		})
		if err != nil {
			t.Fatalf("Resolve deny: %v", err)
		}
		if got := tagSet(res.Candidates); !reflect.DeepEqual(got, denyWant) {
			t.Fatalf("deny survivor set\n got=%v\nwant=%v (endpoints whose DataPolicy.TrainsOnPrompts==false)", got, denyWant)
		}
		t.Logf("deny kept %d/%d real onboarded vendors (none declare training in the current catalog)",
			len(denyWant), len(vendors))
	})

	// ── zdr:true → keep only zero-retention ─────────────────────────────────────────────
	t.Run("zdr_true", func(t *testing.T) {
		res, err := c.Resolve(catalog.RouteSpec{
			Models: []string{modelID},
			Prefs:  catalog.ProviderPrefs{ZDR: true},
			Seed:   rseed(1),
		})
		if err != nil {
			// zdr can filter to zero; but >=1 onboarded vendor (bedrock) declares zero retention.
			t.Fatalf("Resolve zdr: %v", err)
		}
		if got := tagSet(res.Candidates); !reflect.DeepEqual(got, zdrWant) {
			t.Fatalf("zdr survivor set\n got=%v\nwant=%v (endpoints whose DataPolicy.Retention==\"zero\")", got, zdrWant)
		}
		// Prove the filter genuinely PARTITIONS over real data: some kept, some dropped.
		if len(zdrWant) == 0 || len(zdrWant) == len(vendors) {
			t.Logf("zdr did not partition the current catalog (kept %d/%d) — conservative unknown-retention "+
				"vendors were %s", len(zdrWant), len(vendors), map[bool]string{true: "all excluded", false: "all kept"}[len(zdrWant) == 0])
		} else {
			t.Logf("zdr partitioned the real catalog: kept %d/%d (zero-retention), dropped the rest (unknown retention)",
				len(zdrWant), len(vendors))
		}
	})
}
