package descstore_test

// GROUND SOURCE (real SQLite file, restart-proven): the durable descriptor store round-trips
// a validated onboarding bundle, and — the point of the whole store — a bundle written by one
// process is read back by a SECOND store opened over the SAME file after the first is closed.
// A memory map cannot survive the reopen; this is what proves the descriptor catalog is
// durable, exactly as internal/metertest proves the meter's durability.

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/descstore"
)

// sampleOnboarding is a static-discovery vendor expressed purely as data — the exact shape
// the onboarding flow emits and the generic adapter interprets.
func sampleOnboarding(slug string) adapter.Onboarding {
	return adapter.Onboarding{
		Provider: adapter.ProviderDescriptor{
			Slug:        slug,
			DisplayName: "Vendor " + slug,
			BaseURL:     "https://" + slug + ".example.com/v1",
			Auth:        adapter.Auth{Scheme: "bearer", CredentialSource: "operator", KeyEnv: "X_" + slug + "_KEY"},
			OpenAICompat: adapter.OpenAICompat{
				ChatCompletionsPath: "/chat/completions",
				Discovery:           "static",
				Streaming:           "sse",
			},
			DataPolicy: adapter.DataPolicy{Retention: "unknown"},
		},
		Models: []adapter.Model{{
			ID:            slug + "/model-1",
			CanonicalSlug: slug + "/model-1",
			Name:          "Model One",
			ContextLength: 8192,
			Architecture:  adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
			Pricing:       adapter.Pricing{Prompt: "0.000001", Completion: "0.000002"},
		}},
	}
}

func TestSQLiteDescriptorStore_DurableAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "descriptors.db")

	// ---- process 1: write two descriptors, then close (state now lives only in the file) ----
	s1, err := descstore.Open(metering.BackendSQLite, dbPath)
	if err != nil {
		t.Fatalf("open s1: %v", err)
	}
	if err := s1.Put(ctx, sampleOnboarding("groq")); err != nil {
		t.Fatalf("put groq: %v", err)
	}
	if err := s1.Put(ctx, sampleOnboarding("cerebras")); err != nil {
		t.Fatalf("put cerebras: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("close s1: %v", err)
	}

	// ---- process 2: RESTART — a fresh store over the SAME file reads both back ----
	s2, err := descstore.Open(metering.BackendSQLite, dbPath)
	if err != nil {
		t.Fatalf("open s2: %v", err)
	}
	defer s2.Close()

	got, err := s2.List(ctx)
	if err != nil {
		t.Fatalf("list after restart: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("after restart got %d descriptors, want 2", len(got))
	}
	// Stable slug order (cerebras < groq) and full-fidelity round-trip through the file.
	if got[0].Provider.Slug != "cerebras" || got[1].Provider.Slug != "groq" {
		t.Fatalf("slugs after restart = %q,%q; want cerebras,groq", got[0].Provider.Slug, got[1].Provider.Slug)
	}
	if got[1].Provider.BaseURL != "https://groq.example.com/v1" || got[1].Provider.OpenAICompat.Discovery != "static" {
		t.Fatalf("groq descriptor did not round-trip: %+v", got[1].Provider)
	}
	if len(got[1].Models) != 1 || got[1].Models[0].ID != "groq/model-1" || got[1].Models[0].Pricing.Completion != "0.000002" {
		t.Fatalf("groq inline model did not round-trip: %+v", got[1].Models)
	}
}

func TestSQLiteDescriptorStore_PutUpsertsBySlug(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "descriptors.db")
	s, err := descstore.Open(metering.BackendSQLite, dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	onb := sampleOnboarding("groq")
	if err := s.Put(ctx, onb); err != nil {
		t.Fatalf("put v1: %v", err)
	}
	// Re-onboard the same slug with a changed base URL — a Put replaces, never duplicates.
	onb.Provider.BaseURL = "https://groq-v2.example.com/v1"
	if err := s.Put(ctx, onb); err != nil {
		t.Fatalf("put v2: %v", err)
	}
	got, err := s.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("upsert produced %d rows, want 1", len(got))
	}
	if got[0].Provider.BaseURL != "https://groq-v2.example.com/v1" {
		t.Fatalf("upsert did not replace: base=%q", got[0].Provider.BaseURL)
	}
}

func TestOpen_RejectsNonDurableAndRequiresDSN(t *testing.T) {
	// The durable-storage invariant, enforced at the store seam: no in-memory descriptor store.
	if _, err := descstore.Open(metering.BackendMemory, ""); err == nil {
		t.Fatal("Open(memory) must error — the descriptor store must be durable")
	}
	// Table Storage is a durable backend, but a missing DSN fails loudly at boot, never silently.
	if _, err := descstore.Open(metering.BackendTableStorage, ""); err == nil {
		t.Fatal("Open(tablestorage) with no DSN must error — the Azure Storage connection string is required")
	}
	// Memory is the only durable-invariant reject; the three durable backends are all supported.
	if descstore.Supported(metering.BackendMemory) {
		t.Fatal("Supported must be false for memory")
	}
	if !descstore.Supported(metering.BackendSQLite) ||
		!descstore.Supported(metering.BackendPostgres) ||
		!descstore.Supported(metering.BackendTableStorage) {
		t.Fatal("Supported must be true for sqlite, postgres, and tablestorage (the durable backends)")
	}
}
