package descstore_test

// GROUND SOURCE for the TABLE STORAGE descriptor backend (the scale-to-zero sibling of the
// SQLite/Postgres proofs): the SAME durable round-trip + restart, run against a REAL Azure Table
// Storage service obtained by metertest.RequireTableStorage (a DSN via
// METERLIB_TEST_TABLESTORAGE_DSN, else a throwaway Azurite docker container). Nothing is mocked
// at the store boundary — every call is a real HTTPS round-trip to the Table service, exactly as
// a Table Storage deployment selects the descriptor store by config (Backend=tablestorage, same
// DSN as the meter). Slugs and owners carry a per-run nonce so a shared/long-lived Azurite never
// collides across runs, and assertions locate the run's own descriptor rather than counting the
// whole table.

import (
	"context"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/descstore"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

func TestTableStorageDescriptorStore_DurableAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dsn := metertest.RequireTableStorage(t)
	slug := "groq-" + nonce(t)

	// ---- process 1: write, then close (no connection held — scale-to-zero) ----
	s1, err := descstore.Open(metering.BackendTableStorage, dsn)
	if err != nil {
		t.Fatalf("open s1: %v", err)
	}
	if err := s1.Put(ctx, sampleOnboarding(slug)); err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("close s1: %v", err)
	}

	// ---- process 2: RESTART — a fresh store over the SAME Table Storage account reads it back ----
	s2, err := descstore.Open(metering.BackendTableStorage, dsn)
	if err != nil {
		t.Fatalf("open s2: %v", err)
	}
	defer s2.Close()

	got, err := s2.List(ctx)
	if err != nil {
		t.Fatalf("list after restart: %v", err)
	}
	var foundBase string
	found := false
	for i := range got {
		if got[i].Provider.Slug == slug {
			found = true
			foundBase = got[i].Provider.BaseURL
			if len(got[i].Models) != 1 || got[i].Models[0].ID != slug+"/model-1" || got[i].Models[0].Pricing.Completion != "0.000002" {
				t.Fatalf("table storage inline model did not round-trip: %+v", got[i].Models)
			}
			if got[i].Provider.OpenAICompat.Discovery != "static" {
				t.Fatalf("table storage descriptor did not round-trip: %+v", got[i].Provider)
			}
		}
	}
	if !found {
		t.Fatalf("descriptor %q not found after restart among %d rows", slug, len(got))
	}
	if foundBase != "https://"+slug+".example.com/v1" {
		t.Fatalf("table storage descriptor did not round-trip base url: %q", foundBase)
	}
}

func TestTableStorageDescriptorStore_PutUpsertsBySlug(t *testing.T) {
	ctx := context.Background()
	dsn := metertest.RequireTableStorage(t)
	slug := "cerebras-" + nonce(t)

	s, err := descstore.Open(metering.BackendTableStorage, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	onb := sampleOnboarding(slug)
	if err := s.Put(ctx, onb); err != nil {
		t.Fatalf("put v1: %v", err)
	}
	// Re-onboard the same slug with a changed base URL — a Put replaces the bundle, never duplicates.
	onb.Provider.BaseURL = "https://" + slug + "-v2.example.com/v1"
	if err := s.Put(ctx, onb); err != nil {
		t.Fatalf("put v2: %v", err)
	}

	mine, err := s.ListByOwner(ctx, "unclaimed-"+nonce(t)) // sanity: an unowned descriptor is not owned by anyone
	if err != nil {
		t.Fatalf("list by owner: %v", err)
	}
	if len(mine) != 0 {
		t.Fatalf("unowned descriptor leaked into an owner listing: %d", len(mine))
	}

	got, err := s.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	n := 0
	var base string
	for i := range got {
		if got[i].Provider.Slug == slug {
			n++
			base = got[i].Provider.BaseURL
		}
	}
	if n != 1 {
		t.Fatalf("upsert produced %d rows for %q, want 1", n, slug)
	}
	if base != "https://"+slug+"-v2.example.com/v1" {
		t.Fatalf("upsert did not replace: base=%q", base)
	}
}

// TestTableStorageDescriptorStore_OwnershipDurableAcrossRestart — the Table Storage sibling of the
// SQLite/Postgres ownership proofs: a Put via the unchanged writer path starts UNOWNED, the
// additive SetOwner (the OwnerTenant entity property) links it to a provider tenant WITHOUT
// touching the bundle, a re-onboard preserves the owner, OwnerOf/ListByOwner read it back after a
// real restart over the same Table Storage account, and SetOwner("") clears it. Proves the
// additive owner property + merge-upsert semantics on Table Storage.
func TestTableStorageDescriptorStore_OwnershipDurableAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dsn := metertest.RequireTableStorage(t)
	slug := "acme-" + nonce(t)
	owner := "provider-acme-" + nonce(t)

	s1, err := descstore.Open(metering.BackendTableStorage, dsn)
	if err != nil {
		t.Fatalf("open s1: %v", err)
	}
	if err := s1.Put(ctx, sampleOnboarding(slug)); err != nil {
		t.Fatalf("put: %v", err)
	}
	// Backward-compat: a freshly-Put descriptor is unowned (no OwnerTenant property) until claimed.
	if o, ok, err := s1.OwnerOf(ctx, slug); err != nil || ok || o != "" {
		t.Fatalf("fresh table storage descriptor should be unowned: owner=%q ok=%v err=%v", o, ok, err)
	}
	// SetOwner on a vendor with no stored descriptor is a loud error, not a silent no-op.
	if err := s1.SetOwner(ctx, "nonesuch-"+nonce(t), owner); err == nil {
		t.Fatal("set owner on a missing descriptor must error")
	}
	if err := s1.SetOwner(ctx, slug, owner); err != nil {
		t.Fatalf("set owner: %v", err)
	}
	// Re-onboard (writer's Put path) after claiming — the merge upsert must NOT wipe the owner.
	reonb := sampleOnboarding(slug)
	reonb.Provider.BaseURL = "https://" + slug + "-v2.example.com/v1"
	if err := s1.Put(ctx, reonb); err != nil {
		t.Fatalf("re-put: %v", err)
	}
	if o, ok, err := s1.OwnerOf(ctx, slug); err != nil || !ok || o != owner {
		t.Fatalf("re-onboard lost ownership: owner=%q ok=%v err=%v", o, ok, err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("close s1: %v", err)
	}

	// ---- RESTART: a fresh store over the SAME account reads ownership back ----
	s2, err := descstore.Open(metering.BackendTableStorage, dsn)
	if err != nil {
		t.Fatalf("open s2: %v", err)
	}
	defer s2.Close()

	got, ok, err := s2.OwnerOf(ctx, slug)
	if err != nil || !ok || got != owner {
		t.Fatalf("ownership after restart: owner=%q ok=%v err=%v; want %q", got, ok, err, owner)
	}
	mine, err := s2.ListByOwner(ctx, owner)
	if err != nil {
		t.Fatalf("list by owner: %v", err)
	}
	if len(mine) != 1 || mine[0].Provider.Slug != slug {
		t.Fatalf("provider owns %d descriptors; want [%s]", len(mine), slug)
	}
	// The re-onboarded bundle is what persisted (routable), alongside its preserved owner.
	if mine[0].Provider.BaseURL != "https://"+slug+"-v2.example.com/v1" {
		t.Fatalf("owned descriptor did not round-trip re-onboard base url: %q", mine[0].Provider.BaseURL)
	}

	// Clearing sets it back to unowned, durably.
	if err := s2.SetOwner(ctx, slug, ""); err != nil {
		t.Fatalf("clear owner: %v", err)
	}
	if o, ok, err := s2.OwnerOf(ctx, slug); err != nil || ok || o != "" {
		t.Fatalf("cleared descriptor should be unowned: owner=%q ok=%v err=%v", o, ok, err)
	}
	if none, err := s2.ListByOwner(ctx, owner); err != nil || len(none) != 0 {
		t.Fatalf("after clear, owner should list nothing: n=%d err=%v", len(none), err)
	}
}
