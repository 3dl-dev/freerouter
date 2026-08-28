package prefstore_test

// GROUND SOURCE (real SQLite file, restart-proven): the durable product-preference store
// round-trips per-account settings AND per-key display names, and — the point of the whole store
// (freerouter-cec) — a record written by one process is read back by a SECOND store opened over
// the SAME file after the first is closed. A memory map cannot survive the reopen; this is what
// proves product preferences are durable, exactly as internal/descstore proves the descriptor
// catalog and internal/metertest proves the meter's key/balance durability.

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/prefstore"
)

// sampleSettings is a saved account default expressed purely as data — the exact shape the
// settings surface stores (an account-default `provider` object + a data-policy default).
func sampleSettings() core.AccountSettings {
	return core.AccountSettings{
		Provider:       json.RawMessage(`{"order":["backup"],"sort":"price"}`),
		DataCollection: "deny",
	}
}

func sampleKeyMeta(name string) core.KeyMeta {
	// A fixed instant so the round-trip is byte-for-byte comparable across the reopen.
	return core.KeyMeta{Name: name, CreatedAt: time.Unix(1700000000, 0).UTC()}
}

// exerciseStore is the backend-agnostic ProductStore conformance: it drives every seam method and
// asserts the missing-record contract (zero settings, ok=false key meta), an upsert replace, and a
// delete. Run against memory AND every durable backend so all impls prove the same behavior.
func exerciseStore(t *testing.T, s prefstore.Store) {
	t.Helper()
	ctx := context.Background()

	// Missing record: settings is the zero value (no error), key meta is ok=false.
	if got, err := s.GetSettings(ctx, "acct-missing"); err != nil || got.DataCollection != "" || got.Provider != nil {
		t.Fatalf("missing settings: got %+v err %v; want zero", got, err)
	}
	if _, ok, err := s.KeyMeta(ctx, "hash-missing"); err != nil || ok {
		t.Fatalf("missing key meta: ok=%v err=%v; want ok=false", ok, err)
	}
	// Deleting an absent key meta is not an error.
	if err := s.DeleteKeyMeta(ctx, "hash-missing"); err != nil {
		t.Fatalf("delete absent key meta: %v", err)
	}

	// Save + read back settings.
	if err := s.PutSettings(ctx, "acct-1", sampleSettings()); err != nil {
		t.Fatalf("put settings: %v", err)
	}
	got, err := s.GetSettings(ctx, "acct-1")
	if err != nil {
		t.Fatalf("get settings: %v", err)
	}
	if got.DataCollection != "deny" || string(got.Provider) != `{"order":["backup"],"sort":"price"}` {
		t.Fatalf("settings did not round-trip: %+v", got)
	}
	// Upsert replaces, never duplicates/merges.
	repl := core.AccountSettings{Provider: json.RawMessage(`{"order":["primary"]}`), DataCollection: "allow"}
	if err := s.PutSettings(ctx, "acct-1", repl); err != nil {
		t.Fatalf("put settings v2: %v", err)
	}
	if got, _ := s.GetSettings(ctx, "acct-1"); got.DataCollection != "allow" || string(got.Provider) != `{"order":["primary"]}` {
		t.Fatalf("settings upsert did not replace: %+v", got)
	}

	// Save + read back key meta.
	if err := s.SetKeyMeta(ctx, "hash-abc", sampleKeyMeta("prod key")); err != nil {
		t.Fatalf("set key meta: %v", err)
	}
	km, ok, err := s.KeyMeta(ctx, "hash-abc")
	if err != nil || !ok {
		t.Fatalf("get key meta: ok=%v err=%v", ok, err)
	}
	if km.Name != "prod key" || !km.CreatedAt.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("key meta did not round-trip: %+v", km)
	}
	// Upsert replaces the name.
	if err := s.SetKeyMeta(ctx, "hash-abc", sampleKeyMeta("renamed")); err != nil {
		t.Fatalf("set key meta v2: %v", err)
	}
	if km, _, _ := s.KeyMeta(ctx, "hash-abc"); km.Name != "renamed" {
		t.Fatalf("key meta upsert did not replace: %q", km.Name)
	}
	// Delete removes it.
	if err := s.DeleteKeyMeta(ctx, "hash-abc"); err != nil {
		t.Fatalf("delete key meta: %v", err)
	}
	if _, ok, _ := s.KeyMeta(ctx, "hash-abc"); ok {
		t.Fatalf("key meta present after delete")
	}

	// ── Presets (#298): missing, save+read, list is account-scoped, upsert replaces, delete ──
	if _, ok, err := s.GetPreset(ctx, "acct-1", "nope"); err != nil || ok {
		t.Fatalf("missing preset: ok=%v err=%v; want ok=false", ok, err)
	}
	if err := s.DeletePreset(ctx, "acct-1", "nope"); err != nil {
		t.Fatalf("delete absent preset: %v", err)
	}
	if err := s.PutPreset(ctx, "acct-1", samplePreset("fast", "acme/chat")); err != nil {
		t.Fatalf("put preset: %v", err)
	}
	if err := s.PutPreset(ctx, "acct-1", samplePreset("smart", "acme/big")); err != nil {
		t.Fatalf("put preset 2: %v", err)
	}
	// A DIFFERENT account's preset must not leak into acct-1's listing (account isolation).
	if err := s.PutPreset(ctx, "acct-2", samplePreset("other", "acme/chat")); err != nil {
		t.Fatalf("put preset other-acct: %v", err)
	}
	gp, ok, err := s.GetPreset(ctx, "acct-1", "fast")
	if err != nil || !ok {
		t.Fatalf("get preset: ok=%v err=%v", ok, err)
	}
	if gp.Model != "acme/chat" || gp.SystemPrompt != "be terse" || gp.Temperature == nil || *gp.Temperature != 0.2 {
		t.Fatalf("preset did not round-trip: %+v", gp)
	}
	if string(gp.Provider) != `{"sort":"price"}` {
		t.Fatalf("preset provider did not round-trip verbatim: %s", gp.Provider)
	}
	list, err := s.ListPresets(ctx, "acct-1")
	if err != nil {
		t.Fatalf("list presets: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("acct-1 list = %d presets, want 2 (account-scoped): %+v", len(list), list)
	}
	// Upsert replaces (never duplicates).
	replP := samplePreset("fast", "acme/chat")
	replP.Name = "renamed fast"
	if err := s.PutPreset(ctx, "acct-1", replP); err != nil {
		t.Fatalf("put preset upsert: %v", err)
	}
	if list2, _ := s.ListPresets(ctx, "acct-1"); len(list2) != 2 {
		t.Fatalf("upsert changed count to %d, want 2", len(list2))
	}
	if got, _, _ := s.GetPreset(ctx, "acct-1", "fast"); got.Name != "renamed fast" {
		t.Fatalf("upsert did not replace: %q", got.Name)
	}
	// Delete removes just that one.
	if err := s.DeletePreset(ctx, "acct-1", "fast"); err != nil {
		t.Fatalf("delete preset: %v", err)
	}
	if _, ok, _ := s.GetPreset(ctx, "acct-1", "fast"); ok {
		t.Fatalf("preset present after delete")
	}
	if list3, _ := s.ListPresets(ctx, "acct-1"); len(list3) != 1 {
		t.Fatalf("after delete list = %d, want 1", len(list3))
	}
}

// samplePreset is a saved preset expressed purely as data (model + a param + system + provider).
func samplePreset(slug, model string) core.Preset {
	temp := 0.2
	return core.Preset{
		Slug:         slug,
		Name:         slug,
		Model:        model,
		Temperature:  &temp,
		SystemPrompt: "be terse",
		Provider:     json.RawMessage(`{"sort":"price"}`),
		CreatedAt:    time.Unix(1700000000, 0).UTC(),
		UpdatedAt:    time.Unix(1700000000, 0).UTC(),
	}
}

func TestMemoryStore_Conformance(t *testing.T) {
	exerciseStore(t, prefstore.NewMemory())
}

func TestSQLiteStore_Conformance(t *testing.T) {
	s, err := prefstore.Open(metering.BackendSQLite, filepath.Join(t.TempDir(), "prefs.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer s.Close()
	exerciseStore(t, s)
}

func TestSQLiteStore_DurableAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "prefs.db")

	// ---- process 1: write settings + a key name, then close (state now lives only in the file) ----
	s1, err := prefstore.Open(metering.BackendSQLite, dbPath)
	if err != nil {
		t.Fatalf("open s1: %v", err)
	}
	if err := s1.PutSettings(ctx, "acct-1", sampleSettings()); err != nil {
		t.Fatalf("put settings: %v", err)
	}
	if err := s1.SetKeyMeta(ctx, "hash-abc", sampleKeyMeta("prod key")); err != nil {
		t.Fatalf("set key meta: %v", err)
	}
	if err := s1.PutPreset(ctx, "acct-1", samplePreset("fast", "acme/chat")); err != nil {
		t.Fatalf("put preset: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("close s1: %v", err)
	}

	// ---- process 2: RESTART — a fresh store over the SAME file reads both back ----
	s2, err := prefstore.Open(metering.BackendSQLite, dbPath)
	if err != nil {
		t.Fatalf("open s2: %v", err)
	}
	defer s2.Close()

	got, err := s2.GetSettings(ctx, "acct-1")
	if err != nil {
		t.Fatalf("get settings after restart: %v", err)
	}
	if got.DataCollection != "deny" || string(got.Provider) != `{"order":["backup"],"sort":"price"}` {
		t.Fatalf("settings did not survive restart: %+v", got)
	}
	km, ok, err := s2.KeyMeta(ctx, "hash-abc")
	if err != nil || !ok {
		t.Fatalf("key meta after restart: ok=%v err=%v", ok, err)
	}
	if km.Name != "prod key" || !km.CreatedAt.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("key meta did not survive restart: %+v", km)
	}

	// The preset — the #298 record — must survive the reopen too (durable, not a memory map).
	gp, ok, err := s2.GetPreset(ctx, "acct-1", "fast")
	if err != nil || !ok {
		t.Fatalf("preset after restart: ok=%v err=%v", ok, err)
	}
	if gp.Model != "acme/chat" || gp.SystemPrompt != "be terse" ||
		gp.Temperature == nil || *gp.Temperature != 0.2 ||
		string(gp.Provider) != `{"sort":"price"}` {
		t.Fatalf("preset did not survive restart: %+v", gp)
	}
}

func TestOpen_RejectsMemoryAndRequiresDSN(t *testing.T) {
	// BackendMemory is not a durable store: Open rejects it (the caller uses NewMemory for the
	// fixture). Supported reports false for memory, true for the three durable backends.
	if _, err := prefstore.Open(metering.BackendMemory, ""); err == nil {
		t.Fatal("Open(memory) must error — memory is the NewMemory fixture, not a durable Open target")
	}
	if _, err := prefstore.Open(metering.BackendSQLite, ""); err == nil {
		t.Fatal("Open(sqlite) with no DSN must error — the file path is required")
	}
	if _, err := prefstore.Open(metering.BackendTableStorage, ""); err == nil {
		t.Fatal("Open(tablestorage) with no DSN must error — the connection string is required")
	}
	if prefstore.Supported(metering.BackendMemory) {
		t.Fatal("Supported must be false for memory")
	}
	if !prefstore.Supported(metering.BackendSQLite) ||
		!prefstore.Supported(metering.BackendPostgres) ||
		!prefstore.Supported(metering.BackendTableStorage) {
		t.Fatal("Supported must be true for sqlite, postgres, and tablestorage (the durable backends)")
	}
}
