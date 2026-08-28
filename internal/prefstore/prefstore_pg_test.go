package prefstore_test

// GROUND SOURCE for the POSTGRES product-preference backend (the SQL sibling of the SQLite
// proof): the SAME durable round-trip + restart, run against a REAL Postgres obtained by
// metertest.RequirePostgres (an operator DSN via FREEROUTER_TEST_POSTGRES_DSN, else a throwaway
// docker container). Nothing is mocked at the store boundary — every call is a real database
// round-trip through the pgx stdlib driver, exactly as a Postgres deployment selects the
// product store by config (Backend=postgres, same DSN as the meter). Account ids + key hashes
// carry a per-run nonce so a shared external Postgres never collides across runs.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/prefstore"
)

func nonce(t *testing.T) string {
	t.Helper()
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("nonce: %v", err)
	}
	return hex.EncodeToString(b)
}

func TestPostgresStore_Conformance(t *testing.T) {
	dsn := metertest.RequirePostgres(t)
	s, err := prefstore.Open(metering.BackendPostgres, dsn)
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	defer s.Close()
	exerciseStore(t, s)
}

func TestPostgresStore_DurableAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dsn := metertest.RequirePostgres(t)
	acct := "acct-" + nonce(t)
	hash := "hash-" + nonce(t)

	// ---- process 1: write settings + a key name, then close ----
	s1, err := prefstore.Open(metering.BackendPostgres, dsn)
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

	// ---- process 2: RESTART — a fresh store over the SAME database reads both back ----
	s2, err := prefstore.Open(metering.BackendPostgres, dsn)
	if err != nil {
		t.Fatalf("open s2: %v", err)
	}
	defer s2.Close()

	got, err := s2.GetSettings(ctx, acct)
	if err != nil {
		t.Fatalf("get settings after restart: %v", err)
	}
	if got.DataCollection != "deny" || string(got.Provider) != `{"order":["backup"],"sort":"price"}` {
		t.Fatalf("pg settings did not survive restart: %+v", got)
	}
	km, ok, err := s2.KeyMeta(ctx, hash)
	if err != nil || !ok {
		t.Fatalf("pg key meta after restart: ok=%v err=%v", ok, err)
	}
	if km.Name != "prod key" || !km.CreatedAt.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("pg key meta did not survive restart: %+v", km)
	}
}
