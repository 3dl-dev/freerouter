// Package descstore is freerouter's DURABLE PROVIDER-CATALOG store: the persistent home
// for validated adapter.Onboarding bundles (a ProviderDescriptor + its inline model list)
// so a vendor onboarded at runtime survives a restart and is re-registered at the next cold
// start with ZERO compilation (docs/design/two-sided-supply.md §1.4, contract C-12).
//
// BOUNDARY (this is freerouter's PRODUCT CATALOG, never metering-library state): a stored
// record is a pure TRANSLATOR — schema.go guarantees the descriptor carries no cost/tenant/
// balance/byok field, only a key_env REFERENCE (never a secret). Product code owns this store;
// the metering library never learns descriptors exist. The invariant that keeps a deployment
// coherent is ONE physical store, not two: descstore is opened over the SAME hoister-selected
// durable backend + DSN the meter uses (metering.Backend/DSN), so a SQLite deployment keeps its
// descriptors in the same file the meter lives in, and a Postgres deployment in the same
// database — freerouter's own product table beside the metering library's, one store per deployment.
//
// Durability is the point: there is NO in-memory backend here. Open over BackendMemory (or a
// not-yet-implemented durable backend) is a hard error, never a silent non-durable fallback —
// the durable-storage invariant (docs/orchestration-conductor.md) enforced at the store seam.
package descstore

import (
	"context"
	"fmt"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// Store is the durable descriptor catalog. Put upserts a validated onboarding bundle keyed
// by its provider slug (vendor); List returns every stored bundle for cold-start registration.
// A Store holds no secret and computes no cost — it persists translators, nothing more.
type Store interface {
	// Put durably upserts the onboarding bundle under its provider slug. A later Put for the
	// same slug replaces the record (re-onboarding a vendor). The bundle's descriptor must
	// carry a non-empty slug; the secret is never persisted (only Auth.KeyEnv, a reference).
	Put(ctx context.Context, onb adapter.Onboarding) error
	// List returns every stored onboarding bundle, in a stable (slug-ordered) order, for
	// cold-start catalog registration. The slice is freshly read from the durable store.
	List(ctx context.Context) ([]adapter.Onboarding, error)

	// SetOwner records that the provider tenant ownerTenant (a metering-library account id) OWNS the
	// descriptor stored under vendor slug — the product-catalog link between a supply-side
	// participant and the descriptor it onboarded (two-sided-supply §3.1). This is
	// freerouter's OWN catalog metadata (allowed); it is NOT tenancy — the tenant itself
	// lives in the metering library. ownerTenant "" clears ownership. Returns an error if no descriptor is
	// stored under vendor. Additive: it never touches the descriptor bundle Put/List round-trip.
	SetOwner(ctx context.Context, vendor, ownerTenant string) error

	// OwnerOf returns the provider tenant that owns the descriptor stored under vendor, and
	// whether an owner is set (false when the row's owner_tenant is NULL, i.e. a descriptor
	// onboarded before ownership existed, or one never claimed). A missing descriptor is an error.
	OwnerOf(ctx context.Context, vendor string) (ownerTenant string, ok bool, err error)

	// ListByOwner returns every onboarding bundle owned by ownerTenant, in stable slug order —
	// the "list my descriptors" read a provider sees for the vendors it onboarded. Descriptors
	// with a NULL owner are never returned. The slice is freshly read from the durable store.
	ListByOwner(ctx context.Context, ownerTenant string) ([]adapter.Onboarding, error)

	// Close releases the store's backend handle. Reopening the same DSN reads state back.
	Close() error
}

// Open builds a durable descriptor Store over the SAME backend + DSN the meter uses, so a
// deployment has ONE physical store. Only durable SQL backends are supported; BackendMemory
// is rejected (descriptors that vanish on restart defeat zero-compile cold-load), as is any
// backend descstore does not yet implement — the caller learns at boot, never silently.
func Open(backend metering.Backend, dsn string) (Store, error) {
	switch backend {
	case metering.BackendSQLite:
		if dsn == "" {
			return nil, fmt.Errorf("descstore: sqlite backend requires a DSN (descriptor store file path)")
		}
		return openSQLite(dsn)
	case metering.BackendPostgres:
		if dsn == "" {
			return nil, fmt.Errorf("descstore: postgres backend requires a DSN (connection URL)")
		}
		return openPostgres(dsn)
	case metering.BackendMemory:
		return nil, fmt.Errorf("descstore: BackendMemory is not durable — the descriptor store must survive a restart (durable-storage invariant); select sqlite or postgres")
	case metering.BackendTableStorage:
		if dsn == "" {
			return nil, fmt.Errorf("descstore: table storage backend requires a DSN (Azure Storage connection string)")
		}
		return openTableStorage(dsn)
	default:
		return nil, fmt.Errorf("descstore: unknown backend %q", backend)
	}
}

// Supported reports whether Open can build a durable descriptor store for this backend. The
// gateway uses it to decide whether a backend has a durable descriptor source at cold start
// (an unsupported backend still boots — the config-directory catalog source is unaffected —
// it simply has no durable descriptor load yet).
func Supported(backend metering.Backend) bool {
	switch backend {
	case metering.BackendSQLite, metering.BackendPostgres, metering.BackendTableStorage:
		return true
	default:
		return false
	}
}
