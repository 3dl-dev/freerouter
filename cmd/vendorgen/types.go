// Package main implements vendorgen — the mass vendor-onboarding assembler
// (docs/design/vendor-onboarding-automation.md). It reads the committed public
// OpenRouter fixtures (test/oracle/openrouter/{providers,models}.json) plus a curated
// registry (test/oracle/openrouter/vendors.registry.json) and ASSEMBLES
// adapter.Onboarding bundles with REAL pricing lifted from the fixtures — never
// fabricated. It either writes the assembled bundles to disk for review or POSTs
// them to a running instance's descriptor-accept endpoint (freerouter-2d6).
//
// THE ONE BOUNDARY (same as every adapter/onboarding surface): vendorgen computes no
// cost and stores no metering state. Pricing here is the operator's LIST PRICE, lifted
// verbatim from models.json's pricing object — the same boundary internal/adapter and
// internal/onboarding enforce.
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// ProvidersFile mirrors test/oracle/openrouter/providers.json's shape: a top-level
// {"data": [...]} envelope around the provider list (inspected from the real fixture —
// NOT a flat array).
type ProvidersFile struct {
	Data []ProviderRecord `json:"data"`
}

// ProviderRecord is one entry of providers.json — the vendor identity + policy fields
// vendorgen can derive without any per-vendor curation: slug, display name, ToS URL,
// and a coarse region hint from headquarters/datacenters.
type ProviderRecord struct {
	Name              string   `json:"name"`
	Slug              string   `json:"slug"`
	PrivacyPolicyURL  string   `json:"privacy_policy_url"`
	TermsOfServiceURL string   `json:"terms_of_service_url"`
	StatusPageURL     *string  `json:"status_page_url"`
	Headquarters      *string  `json:"headquarters"`
	Datacenters       []string `json:"datacenters"`
}

// ModelsFile mirrors test/oracle/openrouter/models.json's shape: {"data": [...]}. Each
// element decodes directly into adapter.Model — the fixture's per-model JSON shape
// (id/name/context_length/architecture/pricing/top_provider/per_request_limits/
// supported_parameters/links/default_parameters/supported_voices) is already the
// oracle-mirrored shape adapter.Model captures verbatim; unrecognized fixture-only
// fields (reasoning, knowledge_cutoff, expiration_date, pricing.overrides, ...) are
// silently ignored by json.Unmarshal, which is exactly what we want here: vendorgen
// only ever needs the fields adapter.Model already declares.
type ModelsFile struct {
	Data []adapter.Model `json:"data"`
}

// Registry is the curated, hand-grounded per-vendor data vendors.registry.json holds —
// THE breadth lever as DATA (docs/design/vendor-onboarding-automation.md §Build shape).
// Only base_url + auth quirks + (for static discovery) author are ever per-vendor;
// everything else falls back to Default.
type Registry struct {
	Version int                      `json:"version"`
	Vendors map[string]RegistryEntry `json:"vendors"`
	Default RegistryEntry            `json:"default"`
}

// RegistryEntry is one vendor's (or the shared default's) curated knobs. A per-vendor
// entry need only set the fields it deviates on; mergeEntry fills the rest from
// Registry.Default.
type RegistryEntry struct {
	BaseURL           string            `json:"base_url,omitempty"`
	Auth              *RegistryAuth     `json:"auth,omitempty"`
	ChatPath          string            `json:"chat_path,omitempty"`
	ModelsPath        string            `json:"models_path,omitempty"`
	Discovery         string            `json:"discovery,omitempty"` // openai_list | static | none
	Streaming         string            `json:"streaming,omitempty"` // sse | none
	Author            string            `json:"author,omitempty"`    // models.json author key, for static discovery
	Supports          []string          `json:"supports,omitempty"`
	FieldMap          map[string]string `json:"field_map,omitempty"`
	UnsupportedParams []string          `json:"unsupported_params,omitempty"`
	FinishReasonMap   map[string]string `json:"finish_reason_map,omitempty"`
}

// RegistryAuth is a vendor's (or the default's) credential scheme + reference — never a
// secret. Mirrors adapter.Auth's per-field shape so mergeEntry can default field-by-field
// (a vendor overriding only header_name still inherits scheme=bearer from Default, etc).
type RegistryAuth struct {
	Scheme     string `json:"scheme,omitempty"` // bearer | header | query | none
	HeaderName string `json:"header_name,omitempty"`
	QueryParam string `json:"query_param,omitempty"`
	KeyEnv     string `json:"key_env,omitempty"`
}

func loadProviders(path string) ([]ProviderRecord, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("vendorgen: read providers file %s: %w", path, err)
	}
	var f ProvidersFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("vendorgen: parse providers file %s: %w", path, err)
	}
	return f.Data, nil
}

func loadModels(path string) ([]adapter.Model, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("vendorgen: read models file %s: %w", path, err)
	}
	var f ModelsFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("vendorgen: parse models file %s: %w", path, err)
	}
	return f.Data, nil
}

func loadRegistry(path string) (Registry, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Registry{}, fmt.Errorf("vendorgen: read registry file %s: %w", path, err)
	}
	var r Registry
	if err := json.Unmarshal(raw, &r); err != nil {
		return Registry{}, fmt.Errorf("vendorgen: parse registry file %s: %w", path, err)
	}
	if r.Vendors == nil {
		r.Vendors = map[string]RegistryEntry{}
	}
	return r, nil
}

// indexByAuthor buckets the fixture's models by the AUTHOR segment of their id
// ("author/slug" — models.json is keyed by model author, not serving vendor; see
// docs/design/vendor-onboarding-automation.md §structural finding). This is the lookup
// static discovery uses BEFORE re-prefixing ids to the serving vendor's slug.
func indexByAuthor(models []adapter.Model) map[string][]adapter.Model {
	out := map[string][]adapter.Model{}
	for _, m := range models {
		author := authorOf(m.ID)
		if author == "" {
			continue
		}
		out[author] = append(out[author], m)
	}
	return out
}

func authorOf(modelID string) string {
	for i, r := range modelID {
		if r == '/' {
			return modelID[:i]
		}
	}
	return ""
}
