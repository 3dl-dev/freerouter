package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/onboarding"
)

// TestSeedRegistry_EveryVendorAssemblesToAGateCleanBundle proves the SEEDED
// vendors.registry.json is go-live-clean WITHOUT needing a live server: every curated
// vendor assembles, round-trips through the exact same STRUCTURAL gate the
// descriptor-accept endpoint applies (onboarding.ValidateRaw —
// internal/onboarding/validate.go, driven by internal/onboardsvc/descriptor.go's
// AcceptDescriptor step 1), and satisfies the never-bill-0 rule
// (onboardsvc.requireRealPricing is unexported, so this test asserts the identical
// condition directly: every model's prompt AND completion price present and > 0).
//
// It makes NO network call — Validate is purely structural + a live probe is a
// SEPARATE gate stage (onboarding.Gate) this test deliberately does not exercise (the
// task's own ground rule: no live probe in CI).
func TestSeedRegistry_EveryVendorAssemblesToAGateCleanBundle(t *testing.T) {
	providers, byAuthor, registry := mustLoadFixtures(t)
	if len(registry.Vendors) == 0 {
		t.Fatal("vendors.registry.json seed is empty — the deliverable's whole point is curated data")
	}

	providerBySlug := map[string]ProviderRecord{}
	for _, p := range providers {
		providerBySlug[p.Slug] = p
	}

	for slug, entry := range registry.Vendors {
		slug, entry := slug, entry
		t.Run(slug, func(t *testing.T) {
			provider, ok := providerBySlug[slug]
			if !ok {
				t.Fatalf("registry curates %q but providers.json has no such provider record", slug)
			}
			merged := mergeEntry(entry, registry.Default)

			onb, err := assemble(provider, merged, byAuthor)
			if err != nil {
				t.Fatalf("assemble(%s): %v", slug, err)
			}

			raw, err := json.Marshal(onb)
			if err != nil {
				t.Fatalf("marshal(%s): %v", slug, err)
			}

			// The SAME structural gate onboardsvc.AcceptDescriptor runs as step 1 on a
			// submitted descriptor (internal/onboardsvc/descriptor.go: onb, err :=
			// onboarding.ValidateRaw(sub.Descriptor)).
			revalidated, err := onboarding.ValidateRaw(raw)
			if err != nil {
				t.Fatalf("onboarding.ValidateRaw(%s) rejected the seeded vendor's assembled bundle: %v", slug, err)
			}

			// discovery=openai_list (A rows) legitimately has zero inline models — the
			// live probe fills the catalog at go-live time, out of this test's scope.
			// Only assert never-bill-0 pricing on whatever models ARE inline.
			if err := requirePricesNonZero(revalidated.Models); err != nil {
				t.Fatalf("seeded vendor %s: %v", slug, err)
			}
		})
	}
}

// requirePricesNonZero is the never-bill-0 check onboardsvc.requireRealPricing enforces
// server-side (internal/onboardsvc/descriptor.go), duplicated here in its small,
// vendorgen-local form per the task's own guidance (prefer duplicating this one small
// check over exporting/editing onboardsvc): every model's prompt AND completion price
// must be present and strictly positive.
func requirePricesNonZero(models []adapter.Model) error {
	for i, m := range models {
		if err := requirePositivePrice(i, m.ID, "prompt", m.Pricing.Prompt); err != nil {
			return err
		}
		if err := requirePositivePrice(i, m.ID, "completion", m.Pricing.Completion); err != nil {
			return err
		}
	}
	return nil
}

func requirePositivePrice(idx int, modelID, dim, raw string) error {
	if raw == "" {
		return fmt.Errorf("models[%d] (%s).pricing.%s is required and must be non-zero (never-bill-0)", idx, modelID, dim)
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return fmt.Errorf("models[%d] (%s).pricing.%s %q is not a numeric price", idx, modelID, dim, raw)
	}
	if v <= 0 {
		return fmt.Errorf("models[%d] (%s).pricing.%s is %q — must be non-zero (never-bill-0)", idx, modelID, dim, raw)
	}
	return nil
}
