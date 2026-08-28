package descstore_test

// GROUND SOURCE for the POSTGRES descriptor backend (the SQL sibling of the SQLite proof):
// the SAME durable round-trip + restart, run against a REAL Postgres obtained by
// metertest.RequirePostgres (an operator DSN via FREEROUTER_TEST_POSTGRES_DSN, else a
// throwaway docker container). Nothing is mocked at the store boundary — every call is a real
// database round-trip through forge's pgx stdlib driver, exactly as a Postgres deployment
// selects the descriptor store by config (Backend=postgres, same DSN as the meter). Slugs
// carry a per-run nonce so a shared external Postgres never collides across runs.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/descstore"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

func nonce(t *testing.T) string {
	t.Helper()
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("nonce: %v", err)
	}
	return hex.EncodeToString(b)
}

func TestPostgresDescriptorStore_DurableAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dsn := metertest.RequirePostgres(t)
	slug := "groq-" + nonce(t)

	// ---- process 1: write, then close ----
	s1, err := descstore.Open(metering.BackendPostgres, dsn)
	if err != nil {
		t.Fatalf("open s1: %v", err)
	}
	if err := s1.Put(ctx, sampleOnboarding(slug)); err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("close s1: %v", err)
	}

	// ---- process 2: RESTART — fresh store over the SAME database reads it back ----
	s2, err := descstore.Open(metering.BackendPostgres, dsn)
	if err != nil {
		t.Fatalf("open s2: %v", err)
	}
	defer s2.Close()

	got, err := s2.List(ctx)
	if err != nil {
		t.Fatalf("list after restart: %v", err)
	}
	var found *string
	for i := range got {
		if got[i].Provider.Slug == slug {
			b := got[i].Provider.BaseURL
			found = &b
			if len(got[i].Models) != 1 || got[i].Models[0].ID != slug+"/model-1" {
				t.Fatalf("pg inline model did not round-trip: %+v", got[i].Models)
			}
		}
	}
	if found == nil {
		t.Fatalf("descriptor %q not found after restart among %d rows", slug, len(got))
	}
	if *found != "https://"+slug+".example.com/v1" {
		t.Fatalf("pg descriptor did not round-trip base url: %q", *found)
	}
}

// TestPostgresDescriptorStore_OwnershipDurableAcrossRestart — the Postgres sibling of the
// SQLite ownership proof: a descriptor Put with the unchanged writer path starts UNOWNED, an
// additive SetOwner links it to a provider tenant, and OwnerOf/ListByOwner read it back after a
// real restart over the same database. Proves the additive owner_tenant migration + link on PG.
func TestPostgresDescriptorStore_OwnershipDurableAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dsn := metertest.RequirePostgres(t)
	slug := "acme-" + nonce(t)
	owner := "provider-acme-" + nonce(t)

	s1, err := descstore.Open(metering.BackendPostgres, dsn)
	if err != nil {
		t.Fatalf("open s1: %v", err)
	}
	if err := s1.Put(ctx, sampleOnboarding(slug)); err != nil {
		t.Fatalf("put: %v", err)
	}
	// Backward-compat: a freshly-Put descriptor is unowned until claimed.
	if o, ok, err := s1.OwnerOf(ctx, slug); err != nil || ok || o != "" {
		t.Fatalf("fresh pg descriptor should be unowned: owner=%q ok=%v err=%v", o, ok, err)
	}
	if err := s1.SetOwner(ctx, slug, owner); err != nil {
		t.Fatalf("set owner: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("close s1: %v", err)
	}

	s2, err := descstore.Open(metering.BackendPostgres, dsn)
	if err != nil {
		t.Fatalf("open s2: %v", err)
	}
	defer s2.Close()

	got, ok, err := s2.OwnerOf(ctx, slug)
	if err != nil || !ok || got != owner {
		t.Fatalf("pg ownership after restart: owner=%q ok=%v err=%v; want %q", got, ok, err, owner)
	}
	mine, err := s2.ListByOwner(ctx, owner)
	if err != nil {
		t.Fatalf("pg list by owner: %v", err)
	}
	if len(mine) != 1 || mine[0].Provider.Slug != slug {
		t.Fatalf("pg provider owns %d descriptors; want [%s]", len(mine), slug)
	}
}
