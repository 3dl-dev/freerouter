package main

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/adapter/generic"
)

// mergeEntry fills a vendor's registry entry with Default's fields wherever the vendor
// left them zero-value — the "only base_url + auth quirks + author are per-vendor"
// contract (docs/design/vendor-onboarding-automation.md §Build shape). Auth is merged
// field-by-field so a vendor can override e.g. just header_name and still inherit
// scheme=bearer from Default.
func mergeEntry(vendor, def RegistryEntry) RegistryEntry {
	out := def
	if vendor.BaseURL != "" {
		out.BaseURL = vendor.BaseURL
	}
	if vendor.ChatPath != "" {
		out.ChatPath = vendor.ChatPath
	}
	if vendor.ModelsPath != "" {
		out.ModelsPath = vendor.ModelsPath
	}
	if vendor.Discovery != "" {
		out.Discovery = vendor.Discovery
	}
	if vendor.Streaming != "" {
		out.Streaming = vendor.Streaming
	}
	if vendor.Author != "" {
		out.Author = vendor.Author
	}
	if len(vendor.Supports) > 0 {
		out.Supports = vendor.Supports
	}
	if len(vendor.FieldMap) > 0 {
		out.FieldMap = vendor.FieldMap
	}
	if len(vendor.UnsupportedParams) > 0 {
		out.UnsupportedParams = vendor.UnsupportedParams
	}
	if len(vendor.FinishReasonMap) > 0 {
		out.FinishReasonMap = vendor.FinishReasonMap
	}

	var a RegistryAuth
	if def.Auth != nil {
		a = *def.Auth
	}
	if vendor.Auth != nil {
		if vendor.Auth.Scheme != "" {
			a.Scheme = vendor.Auth.Scheme
		}
		if vendor.Auth.HeaderName != "" {
			a.HeaderName = vendor.Auth.HeaderName
		}
		if vendor.Auth.QueryParam != "" {
			a.QueryParam = vendor.Auth.QueryParam
		}
		if vendor.Auth.KeyEnv != "" {
			a.KeyEnv = vendor.Auth.KeyEnv
		}
	}
	out.Auth = &a
	return out
}

// assemble is the pure core of vendorgen: providers.json record + a (already
// default-merged) registry entry + the models.json author index -> a complete
// adapter.Onboarding bundle, ready to write to disk or POST to the descriptor-accept
// endpoint. It fabricates nothing: base_url/auth come from the registry, pricing comes
// verbatim from models.json.
func assemble(provider ProviderRecord, entry RegistryEntry, modelsByAuthor map[string][]adapter.Model) (adapter.Onboarding, error) {
	slug := strings.TrimSpace(provider.Slug)
	if slug == "" {
		return adapter.Onboarding{}, fmt.Errorf("vendorgen: provider record has no slug")
	}
	if strings.TrimSpace(entry.BaseURL) == "" {
		return adapter.Onboarding{}, fmt.Errorf("vendorgen: %s: base_url is required (registry entry and default both empty)", slug)
	}

	var auth RegistryAuth
	if entry.Auth != nil {
		auth = *entry.Auth
	}
	scheme := auth.Scheme
	if scheme == "" {
		scheme = "bearer"
	}
	keyEnv := auth.KeyEnv
	if keyEnv == "" {
		keyEnv = defaultKeyEnv(slug)
	}

	desc := adapter.ProviderDescriptor{
		Slug:        slug,
		DisplayName: provider.Name,
		BaseURL:     entry.BaseURL,
		Auth: adapter.Auth{
			Scheme:           scheme,
			CredentialSource: "operator",
			HeaderName:       auth.HeaderName,
			QueryParam:       auth.QueryParam,
			KeyEnv:           keyEnv,
		},
		OpenAICompat: adapter.OpenAICompat{
			ChatCompletionsPath: entry.ChatPath,
			ModelsPath:          entry.ModelsPath,
			Discovery:           entry.Discovery,
			Streaming:           entry.Streaming,
			Supports:            entry.Supports,
			FieldMap:            entry.FieldMap,
			UnsupportedParams:   entry.UnsupportedParams,
			FinishReasonMap:     entry.FinishReasonMap,
		},
		DataPolicy: dataPolicyFrom(provider),
	}

	var models []adapter.Model
	switch entry.Discovery {
	case generic.DiscoveryOpenAIList:
		// A row: leave Models empty — the generic descriptor-driven adapter live-slurps
		// the vendor's real /models at probe time. No fixture data is trustworthy here
		// (the fixture indexes by model AUTHOR, not serving vendor).
	case generic.DiscoveryStatic, generic.DiscoveryNone, "":
		author := entry.Author
		if author == "" {
			author = slug
		}
		candidates := modelsByAuthor[author]
		if len(candidates) == 0 {
			return adapter.Onboarding{}, fmt.Errorf("vendorgen: %s: no models.json entries for author %q — static discovery needs a real model list", slug, author)
		}
		for _, m := range candidates {
			if !hasRealPrice(m.Pricing) {
				logf("vendorgen: %s: dropping model %s — no real (non-zero) price in models.json fixture", slug, m.ID)
				continue
			}
			m.ID = reprefix(m.ID, slug)
			m.CanonicalSlug = reprefix(m.CanonicalSlug, slug)
			models = append(models, m)
		}
		if len(models) == 0 {
			return adapter.Onboarding{}, fmt.Errorf("vendorgen: %s: every candidate model for author %q was priceless — refusing to ship a priceless vendor", slug, author)
		}
	default:
		return adapter.Onboarding{}, fmt.Errorf("vendorgen: %s: unsupported discovery mode %q (want openai_list|static|none)", slug, entry.Discovery)
	}

	return adapter.Onboarding{Provider: desc, Models: models}, nil
}

// hasRealPrice enforces vendorgen's own never-fabricate/never-bill-0 discipline at
// assembly time — the same rule onboardsvc.requireRealPricing enforces server-side
// (internal/onboardsvc/descriptor.go), applied here so a priceless model is dropped (or
// the vendor rejected outright) before it's ever written or submitted.
func hasRealPrice(p adapter.Pricing) bool {
	prompt, err := strconv.ParseFloat(p.Prompt, 64)
	if err != nil || prompt <= 0 {
		return false
	}
	completion, err := strconv.ParseFloat(p.Completion, 64)
	if err != nil || completion <= 0 {
		return false
	}
	return true
}

// reprefix rewrites a models.json id/canonical_slug from "<fixture-author>/rest" to
// "<vendorSlug>/rest" — the oracle's author/slug id convention (§1.3) applied to the
// SERVING vendor, not the model's original author, per
// docs/design/vendor-onboarding-automation.md's "id re-prefixed slug/…" and
// internal/onboarding.validateDiscovery's requirement that every static model id be
// prefixed with the descriptor's own slug.
func reprefix(id, vendorSlug string) string {
	if id == "" {
		return ""
	}
	if i := strings.IndexByte(id, '/'); i >= 0 {
		return vendorSlug + id[i:]
	}
	return vendorSlug + "/" + id
}

// defaultKeyEnv derives the operator-key env-var REFERENCE for a vendor that didn't
// curate one explicitly: UPPER(slug with non-alnum -> '_') + "_API_KEY".
func defaultKeyEnv(slug string) string {
	var b strings.Builder
	for _, r := range slug {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(unicode.ToUpper(r))
		default:
			b.WriteRune('_')
		}
	}
	b.WriteString("_API_KEY")
	return b.String()
}

// dataPolicyFrom derives the catalog data-policy fields providers.json actually
// carries: the ToS URL and a coarse region hint (headquarters + any listed
// datacenters). providers.json has no retention/trains_on_prompts signal at all (that
// fixture only carries name/slug/privacy/tos/status/headquarters/datacenters) — so
// Retention is stamped "unknown" rather than a fabricated guess, mirroring the
// established in-repo convention (cmd/e2egateway/onboard.go's fakeGenerator uses the
// same "unknown" sentinel for a vendor whose real retention policy isn't known).
func dataPolicyFrom(p ProviderRecord) adapter.DataPolicy {
	var regions []string
	seen := map[string]bool{}
	add := func(r string) {
		r = strings.TrimSpace(r)
		if r == "" || seen[r] {
			return
		}
		seen[r] = true
		regions = append(regions, r)
	}
	if p.Headquarters != nil {
		add(*p.Headquarters)
	}
	for _, dc := range p.Datacenters {
		add(dc)
	}
	return adapter.DataPolicy{
		Retention: "unknown",
		TosURL:    p.TermsOfServiceURL,
		Regions:   regions,
	}
}

func logf(format string, args ...any) {
	fmt.Printf(format+"\n", args...)
}
