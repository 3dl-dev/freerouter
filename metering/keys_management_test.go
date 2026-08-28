package metering_test

// Unit coverage for the key-management additions (list/revoke/delete) the OpenRouter-parity
// key surface (freerouter epic #8) drives through the seam. It exercises them over BOTH the
// in-memory and the durable SQLite backends, so the MemoryKeyStore, the SQL KeyStore, and the
// Runtime passthroughs are all proven (the freerouter-side ground-source test drives only SQLite).

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/3dl-dev/freerouter/metering"
)

const (
	kmKeyA = "acme-sk-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	kmKeyB = "acme-sk-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestKeyManagement_ListRevokeDelete(t *testing.T) {
	for _, tc := range []struct {
		name    string
		backend metering.Backend
	}{
		{"memory", metering.BackendMemory},
		{"sqlite", metering.BackendSQLite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := metering.RuntimeConfig{Backend: tc.backend}
			if tc.backend == metering.BackendSQLite {
				cfg.DSN = filepath.Join(t.TempDir(), "m.db")
			}
			rt, err := metering.Open(cfg)
			if err != nil {
				t.Fatalf("open %s: %v", tc.backend, err)
			}
			t.Cleanup(func() { _ = rt.Close() })

			if err := rt.SeedBillingRoot(ctx, "acct", "sandbox", 0, 0); err != nil {
				t.Fatalf("seed: %v", err)
			}
			if err := rt.MintKey(ctx, kmKeyA, "acct", "", metering.RoleTenant, 0, 0); err != nil {
				t.Fatalf("mint A: %v", err)
			}
			if err := rt.MintKey(ctx, kmKeyB, "acct", "", metering.RoleTenant, 0, 10); err != nil {
				t.Fatalf("mint B: %v", err)
			}

			// ── LIST: both keys, with B carrying the monthly limit. ──
			keys, err := rt.ListKeys(ctx, "acct")
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if len(keys) != 2 {
				t.Fatalf("listed %d keys, want 2", len(keys))
			}
			hashA, hashB := metering.HashToken(kmKeyA), metering.HashToken(kmKeyB)
			byHash := map[string]metering.KeyInfo{}
			for _, k := range keys {
				byHash[k.TokenHash] = k
			}
			if _, ok := byHash[hashA]; !ok {
				t.Fatalf("key A (hash %s) not listed", hashA)
			}
			if b, ok := byHash[hashB]; !ok || b.MonthlyBudget != 10 {
				t.Fatalf("key B not listed with limit 10: %+v", b)
			}

			// Both keys authenticate before any change.
			if _, err := rt.Meter.Resolve(ctx, kmKeyA); err != nil {
				t.Fatalf("resolve A before revoke: %v", err)
			}

			// ── REVOKE (soft disable): A no longer authenticates but STAYS listed as revoked. ──
			if err := rt.RevokeKey(ctx, hashA); err != nil {
				t.Fatalf("revoke A: %v", err)
			}
			if _, err := rt.Meter.Resolve(ctx, kmKeyA); !errors.Is(err, metering.ErrUnauthorized) {
				t.Fatalf("resolve A after revoke = %v, want ErrUnauthorized", err)
			}
			keys, _ = rt.ListKeys(ctx, "acct")
			if len(keys) != 2 {
				t.Fatalf("after revoke listed %d, want 2 (revoke keeps the row)", len(keys))
			}
			var sawRevoked bool
			for _, k := range keys {
				if k.TokenHash == hashA {
					sawRevoked = k.Revoked
				}
			}
			if !sawRevoked {
				t.Fatalf("revoked key A not marked Revoked in the listing")
			}

			// ── DELETE (hard remove): B disappears from the listing and cannot authenticate. ──
			if err := rt.DeleteKey(ctx, hashB); err != nil {
				t.Fatalf("delete B: %v", err)
			}
			if _, err := rt.Meter.Resolve(ctx, kmKeyB); !errors.Is(err, metering.ErrUnauthorized) {
				t.Fatalf("resolve B after delete = %v, want ErrUnauthorized", err)
			}
			keys, _ = rt.ListKeys(ctx, "acct")
			if len(keys) != 1 || keys[0].TokenHash != hashA {
				t.Fatalf("after delete listed %+v, want only key A", keys)
			}

			// ── NOT-FOUND: revoke/delete of an unknown hash is a mapped not-found (404). ──
			if err := rt.RevokeKey(ctx, "no-such-hash"); !errors.Is(err, metering.ErrNotFound) {
				t.Fatalf("revoke unknown = %v, want ErrNotFound", err)
			}
			if err := rt.DeleteKey(ctx, "no-such-hash"); !errors.Is(err, metering.ErrNotFound) {
				t.Fatalf("delete unknown = %v, want ErrNotFound", err)
			}
		})
	}
}
