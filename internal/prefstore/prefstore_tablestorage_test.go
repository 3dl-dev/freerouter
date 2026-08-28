package prefstore_test

// GROUND SOURCE for the TABLE STORAGE product-preference backend (the scale-to-zero sibling of
// the SQLite/Postgres proofs): the SAME durable round-trip + restart, run against a REAL Azure
// Table Storage service obtained by metertest.RequireTableStorage (a DSN via
// METERLIB_TEST_TABLESTORAGE_DSN, else a throwaway Azurite docker container). Nothing is mocked
// at the store boundary — every call is a real HTTPS round-trip to the Table service, exactly as
// a Table Storage deployment selects the product store by config (Backend=tablestorage, same DSN
// as the meter). Account ids + key hashes carry a per-run nonce so a shared/long-lived Azurite
// never collides across runs.

import (
	"context"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/prefstore"
)

func TestTableStorageStore_Conformance(t *testing.T) {
	dsn := metertest.RequireTableStorage(t)
	s, err := prefstore.Open(metering.BackendTableStorage, dsn)
	if err != nil {
		t.Fatalf("open table storage: %v", err)
	}
	defer s.Close()
	exerciseStore(t, s)
}

func TestTableStorageStore_DurableAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dsn := metertest.RequireTableStorage(t)
	acct := "acct" + nonce(t) // table row keys: no dashes needed, keep it alnum-clean
	hash := "hash" + nonce(t)

	// ---- process 1: write settings + a key name, then close (no connection held — scale-to-zero) ----
	s1, err := prefstore.Open(metering.BackendTableStorage, dsn)
	if err != nil {
		t.Fatalf("open s1: %v", err)
	}
	if err := s1.PutSettings(ctx, acct, sampleSettings()); err != nil {
		t.Fatalf("put settings: %v", err)
	}
	if err := s1.SetKeyMeta(ctx, hash, sampleKeyMeta("prod key")); err != nil {
		t.Fatalf("set key meta: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("close s1: %v", err)
	}

	// ---- process 2: RESTART — a fresh store over the SAME Table Storage account reads both back ----
	s2, err := prefstore.Open(metering.BackendTableStorage, dsn)
	if err != nil {
		t.Fatalf("open s2: %v", err)
	}
	defer s2.Close()

	got, err := s2.GetSettings(ctx, acct)
	if err != nil {
		t.Fatalf("get settings after restart: %v", err)
	}
	if got.DataCollection != "deny" || string(got.Provider) != `{"order":["backup"],"sort":"price"}` {
		t.Fatalf("table storage settings did not survive restart: %+v", got)
	}
	km, ok, err := s2.KeyMeta(ctx, hash)
	if err != nil || !ok {
		t.Fatalf("table storage key meta after restart: ok=%v err=%v", ok, err)
	}
	if km.Name != "prod key" || !km.CreatedAt.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("table storage key meta did not survive restart: %+v", km)
	}

	// Delete survives too: removing the key name and reopening must not resurrect it.
	if err := s2.DeleteKeyMeta(ctx, hash); err != nil {
		t.Fatalf("delete key meta: %v", err)
	}
	s3, err := prefstore.Open(metering.BackendTableStorage, dsn)
	if err != nil {
		t.Fatalf("open s3: %v", err)
	}
	defer s3.Close()
	if _, ok, _ := s3.KeyMeta(ctx, hash); ok {
		t.Fatalf("deleted key meta resurrected after restart")
	}
}
