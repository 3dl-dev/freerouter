package main

import (
	"strconv"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/adapter/generic"
)

// Real committed fixture paths — the same ones the CLI defaults to. Tests read the ACTUAL
// oracle fixtures (never a hand-rolled stand-in) so "pricing lands from models.json" and
// "an A-row omits the model list" are proven against ground truth, not a fake.
const (
	fixtureProviders = "../../test/oracle/openrouter/providers.json"
	fixtureModels    = "../../test/oracle/openrouter/models.json"
	fixtureRegistry  = "../../test/oracle/openrouter/vendors.registry.json"
)

func mustLoadFixtures(t *testing.T) ([]ProviderRecord, map[string][]adapter.Model, Registry) {
	t.Helper()
	providers, err := loadProviders(fixtureProviders)
	if err != nil {
		t.Fatalf("load providers.json: %v", err)
	}
	models, err := loadModels(fixtureModels)
	if err != nil {
		t.Fatalf("load models.json: %v", err)
	}
	registry, err := loadRegistry(fixtureRegistry)
	if err != nil {
		t.Fatalf("load vendors.registry.json: %v", err)
	}
	return providers, indexByAuthor(models), registry
}

func findProvider(t *testing.T, providers []ProviderRecord, slug string) ProviderRecord {
	t.Helper()
	for _, p := range providers {
		if p.Slug == slug {
			return p
		}
	}
	t.Fatalf("providers.json fixture has no record for slug %q", slug)
	return ProviderRecord{}
}

// TestAssemble_ARowOmitsModelsAndUsesRegistryBaseURL proves an openai_list ("A row")
// vendor assembles to a descriptor with the registry's base_url/auth and an EMPTY model
// list — the generic adapter live-slurps at probe time, per
// docs/design/vendor-onboarding-automation.md.
func TestAssemble_ARowOmitsModelsAndUsesRegistryBaseURL(t *testing.T) {
	providers, byAuthor, registry := mustLoadFixtures(t)
	provider := findProvider(t, providers, "openai")
	entry, ok := registry.Vendors["openai"]
	if !ok {
		t.Fatalf("registry has no openai entry")
	}
	merged := mergeEntry(entry, registry.Default)
	if merged.Discovery != generic.DiscoveryOpenAIList {
		t.Fatalf("expected openai to be an openai_list (A) row in the seed registry, got %q", merged.Discovery)
	}

	onb, err := assemble(provider, merged, byAuthor)
	if err != nil {
		t.Fatalf("assemble(openai): %v", err)
	}
	if onb.Provider.Slug != "openai" {
		t.Errorf("slug = %q, want openai", onb.Provider.Slug)
	}
	if onb.Provider.BaseURL != entry.BaseURL {
		t.Errorf("base_url = %q, want registry's %q", onb.Provider.BaseURL, entry.BaseURL)
	}
	if onb.Provider.Auth.Scheme != "bearer" {
		t.Errorf("auth.scheme = %q, want bearer (from default)", onb.Provider.Auth.Scheme)
	}
	if onb.Provider.Auth.KeyEnv != "OPENAI_API_KEY" {
		t.Errorf("auth.key_env = %q, want OPENAI_API_KEY (default derivation)", onb.Provider.Auth.KeyEnv)
	}
	if len(onb.Models) != 0 {
		t.Errorf("A-row (openai_list) must leave Models empty, got %d", len(onb.Models))
	}
	if onb.Provider.OpenAICompat.ChatCompletionsPath != "/chat/completions" {
		t.Errorf("chat path = %q, want default /chat/completions", onb.Provider.OpenAICompat.ChatCompletionsPath)
	}
}

// TestAssemble_BRowFillsRealPricingFromModelsJSON proves a static ("B row") vendor's
// model list is filled from models.json with REAL, non-fabricated pricing, and that each
// model id is re-prefixed to the SERVING vendor's slug (not the model's original
// fixture author) — required by internal/onboarding.validateDiscovery.
func TestAssemble_BRowFillsRealPricingFromModelsJSON(t *testing.T) {
	providers, byAuthor, registry := mustLoadFixtures(t)
	provider := findProvider(t, providers, "google-ai-studio")
	entry, ok := registry.Vendors["google-ai-studio"]
	if !ok {
		t.Fatalf("registry has no google-ai-studio entry")
	}
	merged := mergeEntry(entry, registry.Default)
	if merged.Discovery != generic.DiscoveryStatic {
		t.Fatalf("expected google-ai-studio to be a static (B) row in the seed registry, got %q", merged.Discovery)
	}
	if merged.Author != "google" {
		t.Fatalf("expected google-ai-studio's registry author to be the models.json author key %q, got %q", "google", merged.Author)
	}

	onb, err := assemble(provider, merged, byAuthor)
	if err != nil {
		t.Fatalf("assemble(google-ai-studio): %v", err)
	}
	if len(onb.Models) == 0 {
		t.Fatalf("expected a non-empty static model list for google-ai-studio")
	}
	rawByAuthor := byAuthor["google"]
	if len(onb.Models) >= len(rawByAuthor) {
		// The fixture is known to carry at least one zero-priced "google" model
		// (e.g. a :free variant or an audio-only model) that assemble must drop.
		t.Fatalf("expected assemble to have dropped at least one priceless model (assembled %d, fixture had %d)", len(onb.Models), len(rawByAuthor))
	}
	for _, m := range onb.Models {
		if !strings.HasPrefix(m.ID, "google-ai-studio/") {
			t.Errorf("model id %q is not re-prefixed to the serving vendor slug google-ai-studio/", m.ID)
		}
		prompt, err := strconv.ParseFloat(m.Pricing.Prompt, 64)
		if err != nil || prompt <= 0 {
			t.Errorf("model %s: prompt price %q is not a real positive price", m.ID, m.Pricing.Prompt)
		}
		completion, err := strconv.ParseFloat(m.Pricing.Completion, 64)
		if err != nil || completion <= 0 {
			t.Errorf("model %s: completion price %q is not a real positive price", m.ID, m.Pricing.Completion)
		}
	}
}

// TestAssemble_PricelessStaticListErrors proves assemble refuses to ship a B-row vendor
// whose ENTIRE candidate model list is priceless — it must not silently emit an
// empty-but-"successful" bundle (that would sail through the discovery=static
// non-empty-list check in internal/onboarding.validateDiscovery only to violate
// never-bill-0 downstream; vendorgen catches it at assembly time instead).
func TestAssemble_PricelessStaticListErrors(t *testing.T) {
	provider := ProviderRecord{Slug: "priceless-vendor", Name: "Priceless Vendor"}
	entry := mergeEntry(RegistryEntry{
		BaseURL:   "https://api.example.com/v1",
		Discovery: generic.DiscoveryStatic,
		Author:    "priceless-author",
	}, RegistryEntry{
		ChatPath:  "/chat/completions",
		Streaming: "sse",
		Auth:      &RegistryAuth{Scheme: "bearer"},
	})
	byAuthor := map[string][]adapter.Model{
		"priceless-author": {
			{ID: "priceless-author/free-model", Name: "Free Model", Pricing: adapter.Pricing{Prompt: "0", Completion: "0"}},
			{ID: "priceless-author/unpriced-model", Name: "Unpriced Model", Pricing: adapter.Pricing{Prompt: "", Completion: ""}},
		},
	}

	_, err := assemble(provider, entry, byAuthor)
	if err == nil {
		t.Fatal("expected assemble to error on an all-priceless static candidate list, got nil error")
	}
}

// TestAssemble_MissingAuthorErrors proves a static-discovery vendor whose curated
// author has NO models.json entries at all fails loudly rather than shipping an
// empty-model bundle.
func TestAssemble_MissingAuthorErrors(t *testing.T) {
	provider := ProviderRecord{Slug: "ghost-vendor", Name: "Ghost Vendor"}
	entry := mergeEntry(RegistryEntry{
		BaseURL:   "https://api.example.com/v1",
		Discovery: generic.DiscoveryStatic,
		Author:    "nobody-publishes-this-author",
	}, RegistryEntry{Auth: &RegistryAuth{Scheme: "bearer"}})

	_, err := assemble(provider, entry, map[string][]adapter.Model{})
	if err == nil {
		t.Fatal("expected assemble to error when the curated author has zero models.json entries")
	}
}

// TestDefaultKeyEnv_Derivation proves the UPPER(slug with non-alnum -> '_') + _API_KEY
// derivation vendorgen falls back to when a registry entry omits auth.key_env.
func TestDefaultKeyEnv_Derivation(t *testing.T) {
	cases := map[string]string{
		"openai":           "OPENAI_API_KEY",
		"google-ai-studio": "GOOGLE_AI_STUDIO_API_KEY",
		"x.ai":             "X_AI_API_KEY",
	}
	for slug, want := range cases {
		if got := defaultKeyEnv(slug); got != want {
			t.Errorf("defaultKeyEnv(%q) = %q, want %q", slug, got, want)
		}
	}
}

// TestAssemble_KeyEnvDefaultsWhenRegistryOmitsIt proves a registry entry that sets no
// auth.key_env falls back to the derived default, end to end through assemble.
func TestAssemble_KeyEnvDefaultsWhenRegistryOmitsIt(t *testing.T) {
	provider := ProviderRecord{Slug: "acme-vendor", Name: "Acme Vendor"}
	entry := mergeEntry(RegistryEntry{BaseURL: "https://api.acme.example/v1"}, RegistryEntry{
		ChatPath: "/chat/completions", Discovery: generic.DiscoveryOpenAIList, ModelsPath: "/models",
		Streaming: "sse", Auth: &RegistryAuth{Scheme: "bearer"},
	})
	onb, err := assemble(provider, entry, nil)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if onb.Provider.Auth.KeyEnv != "ACME_VENDOR_API_KEY" {
		t.Errorf("key_env = %q, want ACME_VENDOR_API_KEY", onb.Provider.Auth.KeyEnv)
	}
}

// TestMergeEntry_AuthQuirkOverridesOnlyOneField proves a vendor that curates only
// auth.header_name still inherits every other field (scheme, discovery, chat path,
// streaming, base default auth fields) from Default — the "only base_url + auth
// quirks... fall back to default" contract.
func TestMergeEntry_AuthQuirkOverridesOnlyOneField(t *testing.T) {
	def := RegistryEntry{
		ChatPath:   "/chat/completions",
		ModelsPath: "/models",
		Discovery:  generic.DiscoveryOpenAIList,
		Streaming:  "sse",
		Auth:       &RegistryAuth{Scheme: "bearer", KeyEnv: "SHOULD_NOT_BE_USED"},
	}
	vendor := RegistryEntry{
		BaseURL: "https://api.header-quirk.example/v1",
		Auth:    &RegistryAuth{HeaderName: "x-api-key"},
	}

	merged := mergeEntry(vendor, def)
	if merged.BaseURL != vendor.BaseURL {
		t.Errorf("base_url = %q, want vendor's own %q", merged.BaseURL, vendor.BaseURL)
	}
	if merged.Discovery != def.Discovery {
		t.Errorf("discovery = %q, want inherited default %q", merged.Discovery, def.Discovery)
	}
	if merged.ChatPath != def.ChatPath || merged.ModelsPath != def.ModelsPath || merged.Streaming != def.Streaming {
		t.Errorf("expected chat/models path + streaming to be inherited from default, got %+v", merged)
	}
	if merged.Auth.Scheme != "bearer" {
		t.Errorf("auth.scheme = %q, want inherited default bearer", merged.Auth.Scheme)
	}
	if merged.Auth.HeaderName != "x-api-key" {
		t.Errorf("auth.header_name = %q, want vendor's own override x-api-key", merged.Auth.HeaderName)
	}
	if merged.Auth.KeyEnv != "SHOULD_NOT_BE_USED" {
		t.Errorf("auth.key_env should still inherit from default when the vendor doesn't override it, got %q", merged.Auth.KeyEnv)
	}
}

// TestReprefix proves the models.json id/canonical_slug re-prefix from the model's
// original fixture author to the SERVING vendor's slug.
func TestReprefix(t *testing.T) {
	cases := []struct{ id, slug, want string }{
		{"google/gemini-x", "google-ai-studio", "google-ai-studio/gemini-x"},
		{"anthropic/claude-opus-5", "anthropic", "anthropic/claude-opus-5"},
		{"bare-id-no-slash", "vendor", "vendor/bare-id-no-slash"},
		{"", "vendor", ""},
	}
	for _, c := range cases {
		if got := reprefix(c.id, c.slug); got != c.want {
			t.Errorf("reprefix(%q, %q) = %q, want %q", c.id, c.slug, got, c.want)
		}
	}
}

// TestAssemble_MissingBaseURLErrors proves a vendor with neither a registry base_url nor
// a default one fails loudly instead of shipping an unroutable descriptor.
func TestAssemble_MissingBaseURLErrors(t *testing.T) {
	provider := ProviderRecord{Slug: "no-base-url", Name: "No Base URL"}
	entry := mergeEntry(RegistryEntry{}, RegistryEntry{Discovery: generic.DiscoveryOpenAIList})
	_, err := assemble(provider, entry, nil)
	if err == nil {
		t.Fatal("expected assemble to error when base_url is empty everywhere")
	}
}
