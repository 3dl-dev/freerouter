package descstore_test

// GROUND SOURCE (real SQLite file, restart-proven): descriptor OWNERSHIP — the additive
// owner_tenant link between a descriptor and the provider tenant that onboarded it
// (two-sided-supply §3.1). Proves the column is additive and backward-compatible (a
// descriptor Put before any owner is set reads back as UNOWNED), that SetOwner/OwnerOf/
// ListByOwner round-trip, and that ownership survives a restart across the same file.

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/descstore"
)

// TestOwnership_AdditiveAndBackwardCompatible — a descriptor stored with the existing Put
// path (unchanged signature the onboarding writer uses) starts UNOWNED; SetOwner links it to
// a provider tenant; OwnerOf/ListByOwner read it back. Then a restart over the same file keeps
// the ownership. This is the additive contract the concurrent onboarding writer relies on.
func TestOwnership_AdditiveAndBackwardCompatible(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "descriptors.db")

	s1, err := descstore.Open(metering.BackendSQLite, dbPath)
	if err != nil {
		t.Fatalf("open s1: %v", err)
	}

	// The onboarding writer's Put path is untouched — a descriptor lands with NO owner.
	if err := s1.Put(ctx, sampleOnboarding("groq")); err != nil {
		t.Fatalf("put groq: %v", err)
	}
	if err := s1.Put(ctx, sampleOnboarding("cerebras")); err != nil {
		t.Fatalf("put cerebras: %v", err)
	}

	// Backward-compat: a freshly-Put descriptor is UNOWNED (owner_tenant NULL), never an error.
	if owner, ok, err := s1.OwnerOf(ctx, "groq"); err != nil || ok || owner != "" {
		t.Fatalf("fresh descriptor should be unowned: owner=%q ok=%v err=%v", owner, ok, err)
	}

	// A provider claims two of its onboarded descriptors; a third stays with another provider.
	const providerA = "provider-acme-abc123"
	const providerB = "provider-globex-def456"
	if err := s1.SetOwner(ctx, "groq", providerA); err != nil {
		t.Fatalf("set owner groq: %v", err)
	}
	if err := s1.SetOwner(ctx, "cerebras", providerB); err != nil {
		t.Fatalf("set owner cerebras: %v", err)
	}

	// SetOwner on a vendor with no stored descriptor is a loud error, not a silent no-op.
	if err := s1.SetOwner(ctx, "nonesuch", providerA); err == nil {
		t.Fatal("set owner on a missing descriptor must error")
	}

	if err := s1.Close(); err != nil {
		t.Fatalf("close s1: %v", err)
	}

	// ---- RESTART: a fresh store over the SAME file reads ownership back ----
	s2, err := descstore.Open(metering.BackendSQLite, dbPath)
	if err != nil {
		t.Fatalf("open s2: %v", err)
	}
	defer s2.Close()

	owner, ok, err := s2.OwnerOf(ctx, "groq")
	if err != nil || !ok || owner != providerA {
		t.Fatalf("after restart groq owner = %q ok=%v err=%v; want %q", owner, ok, err, providerA)
	}

	// "list my descriptors" returns exactly the provider's own vendors, in stable slug order.
	mine, err := s2.ListByOwner(ctx, providerA)
	if err != nil {
		t.Fatalf("list by owner A: %v", err)
	}
	if len(mine) != 1 || mine[0].Provider.Slug != "groq" {
		t.Fatalf("provider A owns %d descriptors %v; want [groq]", len(mine), slugs(mine))
	}
	other, err := s2.ListByOwner(ctx, providerB)
	if err != nil {
		t.Fatalf("list by owner B: %v", err)
	}
	if len(other) != 1 || other[0].Provider.Slug != "cerebras" {
		t.Fatalf("provider B owns %d descriptors %v; want [cerebras]", len(other), slugs(other))
	}
	// A provider that owns nothing sees an empty list, never someone else's descriptors.
	none, err := s2.ListByOwner(ctx, "provider-nobody-000000")
	if err != nil {
		t.Fatalf("list by owner none: %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("unknown provider should own nothing, got %v", slugs(none))
	}
}

// TestOwnership_ClearAndReassign — SetOwner("") clears ownership back to NULL, and a
// re-onboard (Put) of an already-owned descriptor preserves its owner (Put touches only the
// bundle blob, never the ownership link).
func TestOwnership_ClearAndReassign(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "descriptors.db")
	s, err := descstore.Open(metering.BackendSQLite, dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	if err := s.Put(ctx, sampleOnboarding("groq")); err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := s.SetOwner(ctx, "groq", "provider-acme-abc123"); err != nil {
		t.Fatalf("set owner: %v", err)
	}

	// Re-onboard the same vendor (the writer's Put path) — ownership must be preserved.
	onb := sampleOnboarding("groq")
	onb.Provider.BaseURL = "https://groq-v2.example.com/v1"
	if err := s.Put(ctx, onb); err != nil {
		t.Fatalf("re-put: %v", err)
	}
	if owner, ok, err := s.OwnerOf(ctx, "groq"); err != nil || !ok || owner != "provider-acme-abc123" {
		t.Fatalf("re-onboard lost ownership: owner=%q ok=%v err=%v", owner, ok, err)
	}

	// Clearing sets it back to unowned.
	if err := s.SetOwner(ctx, "groq", ""); err != nil {
		t.Fatalf("clear owner: %v", err)
	}
	if owner, ok, err := s.OwnerOf(ctx, "groq"); err != nil || ok || owner != "" {
		t.Fatalf("cleared descriptor should be unowned: owner=%q ok=%v err=%v", owner, ok, err)
	}
}

func slugs(onbs []adapter.Onboarding) []string {
	out := make([]string, len(onbs))
	for i, o := range onbs {
		out[i] = o.Provider.Slug
	}
	return out
}
