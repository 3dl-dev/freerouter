package prefstore

// prefstore.go is the DURABLE selection seam for freerouter's product-preference store: the
// per-account settings (default provider prefs + privacy) and per-key display names that the
// core.ProductStore interface persists. Memory (memory.go) is the process-local fixture; the
// durable backends here (sqlite.go / postgres.go / tablestorage.go) make those preferences
// SURVIVE A RESTART, exactly as the metering library's key/balance/tenant records already do.
//
// BOUNDARY (this is freerouter's PRODUCT data, never metering-library state): a stored record is
// a routing-preference default or a UX label — no balance, usage, tenant, or credential. Product
// code owns this store; the metering library never learns these fields, which is what keeps it
// forge-2.0-extractable. The invariant that keeps a deployment coherent is ONE physical store,
// not two: the durable prefstore is opened over the SAME hoister-selected backend + DSN the meter
// uses (metering.Backend/DSN), so freerouter's own product tables sit BESIDE the metering
// library's tables in the one SQLite file / Postgres database / Table Storage account — exactly
// the descstore precedent (internal/descstore), a freerouter-owned durable table on the shared DSN.
//
// Unlike descstore, the in-memory backend is a VALID selection here: the product-preference seam
// has a legitimate fixture (the dev/e2e gateway and the ground-source tests). The gateway picks
// the durable prefstore when the backend Supports it, and the memory fixture otherwise — no
// silent non-durable fallback for a backend that IS durable.

import (
	"fmt"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/core"
)

// Store is a core.ProductStore that also releases a backend handle on Close. The durable
// backends hold a database/sql handle (SQLite/Postgres) or none at all (Table Storage, a
// stateless HTTP service); Memory holds nothing and its Close is a no-op. The gateway holds the
// selected Store for the gateway's lifetime and Closes it uniformly, durable or fixture.
type Store interface {
	core.ProductStore
	// Close releases the store's backend handle. Reopening the same DSN reads state back.
	Close() error
}

// Open builds a durable product-preference Store over the SAME backend + DSN the meter uses, so
// a deployment has ONE physical store (freerouter's product tables beside the metering library's).
// Only durable SQL / Table Storage backends are supported here; BackendMemory is NOT a durable
// store and is rejected — the caller selects the Memory fixture directly for that case (see
// Supported). A backend prefstore does not implement is a loud boot error, never a silent
// non-durable fallback.
func Open(backend metering.Backend, dsn string) (Store, error) {
	switch backend {
	case metering.BackendSQLite:
		if dsn == "" {
			return nil, fmt.Errorf("prefstore: sqlite backend requires a DSN (product-store file path)")
		}
		return openSQLite(dsn)
	case metering.BackendPostgres:
		if dsn == "" {
			return nil, fmt.Errorf("prefstore: postgres backend requires a DSN (connection URL)")
		}
		return openPostgres(dsn)
	case metering.BackendTableStorage:
		if dsn == "" {
			return nil, fmt.Errorf("prefstore: table storage backend requires a DSN (Azure Storage connection string)")
		}
		return openTableStorage(dsn)
	case metering.BackendMemory:
		return nil, fmt.Errorf("prefstore: BackendMemory is not a durable store — use NewMemory for the fixture, or select a durable backend (sqlite/postgres/tablestorage)")
	default:
		return nil, fmt.Errorf("prefstore: unknown backend %q", backend)
	}
}

// Supported reports whether Open can build a DURABLE product-preference store for this backend.
// The gateway uses it to decide whether to construct the durable prefstore over the meter's
// backend + DSN, or fall back to the Memory fixture (memory / absent backend). It mirrors
// descstore.Supported: true for the three durable backends, false for memory.
func Supported(backend metering.Backend) bool {
	switch backend {
	case metering.BackendSQLite, metering.BackendPostgres, metering.BackendTableStorage:
		return true
	default:
		return false
	}
}

var _ Store = (*Memory)(nil)
