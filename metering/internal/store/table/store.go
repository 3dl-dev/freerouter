// Package table is the metering library's Azure Table Storage durable backend — the
// SCALE-TO-ZERO sibling of the store/sql (SQLite+Postgres) backend. It implements the
// exact same domain store interfaces (tenant.AccountStore, identity.KeyStore,
// ledger.BalanceStore + ReservationStore, budget.SpendingStore, and the usage
// RecordingMeter) over Azure Table Storage's primitives instead of database/sql.
//
// Table Storage is a stateless HTTP service: nothing here holds a connection, so a
// serverless host (Azure Functions, a container idling to zero replicas) keeps NO
// always-on socket — each call is an independent HTTPS request and state survives a
// process restart because it lives in Table Storage, not a memory map. This is the
// whole point of the scale-to-zero posture, which is why Close() is a deliberate no-op.
//
// The two correctness guarantees the money path relies on are preserved over Table
// Storage's server-native primitives rather than SQL transactions:
//
//   - ETag CAS on every balance/counter mutation: read the entity (which carries the
//     server's ETag), then UpdateEntity with IfMatch:etag. A 412 Precondition Failed
//     maps to the domain ErrETagMismatch / ErrConflict so the limiter re-reads and
//     retries — the same retry contract the sql backend gives with a version column.
//   - Atomic reservation claim (the double-settle guard): LoadAndDelete reads the
//     reservation entity by id (capturing its ETag), then issues a conditional
//     DeleteEntity{IfMatch:etag}. A 404 (already gone) or 412 (someone else claimed it
//     first) maps to ErrReservationNotFound, so exactly one of two concurrent claimers
//     wins and a settle can never double-spend. This is the TOCTOU guarantee the sql
//     backend gets from DELETE ... RETURNING / read-delete-in-tx, reproduced with
//     conditional delete.
//
// There are no transactions. Money is int64 µUSD, stored as decimal-string properties
// (never bare JSON numbers, which Table Storage would coerce to Edm.Int32/Edm.Double
// and silently corrupt large int64 balances).
//
// Extraction invariant: this package imports only the standard library and the storage
// driver (Azure/azure-sdk-for-go/sdk/{data/aztables,azcore}) plus the library-internal
// domain packages — never the freerouter tree.
package table

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/data/aztables"
)

// Table names. Azure table names must be alphanumeric and start with a letter (no
// underscores), so they cannot literally be the snake_case SQL table names — same
// tables, spelled for Table Storage. They share the ONE storage account beside
// descstore's ProviderDescriptors table.
const (
	tableAccounts             = "MeteringAccounts"
	tableKeys                 = "MeteringKeys"
	tableBalances             = "MeteringBalances"
	tableReservations         = "MeteringReservations"
	tableSpendingBudgets      = "MeteringSpendingBudgets"
	tableSpendingReservations = "MeteringSpendingReservations"
	tableUsageEvents          = "MeteringUsageEvents"
)

// Fixed partition keys. Where a store's natural key is a single opaque id (accounts,
// keys, reservations, usage) the whole table lives under one partition so a point
// lookup by RowKey is a direct GetEntity and List is a one-partition scan — mirroring
// how descstore keeps its whole catalog in one partition. Balances instead partition
// by the billing account id so each account's balance sits in its own partition.
const (
	partAccount     = "account"
	partKey         = "key"
	partReservation = "reservation"
	partSpendRes    = "spendres"
	partUsage       = "usage"
	rowBalance      = "balance" // fixed RowKey; balance entity is (accountID, "balance")
)

// Stores is the set of Azure Table Storage store implementations, one aztables.Client
// per table, all against the one storage account. It is the Table Storage analogue of
// the sql package's Stores: it exposes each domain store interface the metering seam
// wires. Close is a no-op — Table Storage holds no connection (scale-to-zero).
type Stores struct {
	Keys         *KeyStore
	Accounts     *AccountStore
	Balances     *BalanceStore
	Reservations *ReservationStore
	Spending     *SpendingStore
	Usage        *UsageMeter
}

// Open parses the Azure Storage connection string (the standard format that covers both
// real Azure and the Azurite emulator — the same string descstore's Table Storage
// backend and the meter share), provisions every metering table idempotently (ignoring
// the 409 "already exists"), and returns the wired stores. No connection is held
// afterward; each store issues stateless HTTPS requests.
func Open(dsn string) (*Stores, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("tablestore: table storage backend requires a DSN (Azure Storage connection string)")
	}
	svc, err := aztables.NewServiceClientFromConnectionString(dsn, nil)
	if err != nil {
		return nil, fmt.Errorf("tablestore: parse connection string: %w", err)
	}
	for _, name := range []string{
		tableAccounts, tableKeys, tableBalances, tableReservations,
		tableSpendingBudgets, tableSpendingReservations, tableUsageEvents,
	} {
		if _, err := svc.CreateTable(context.Background(), name, nil); err != nil {
			if !isTableAlreadyExists(err) {
				return nil, fmt.Errorf("tablestore: create table %q: %w", name, err)
			}
		}
	}
	return &Stores{
		Keys:         &KeyStore{client: svc.NewClient(tableKeys)},
		Accounts:     &AccountStore{client: svc.NewClient(tableAccounts)},
		Balances:     &BalanceStore{client: svc.NewClient(tableBalances)},
		Reservations: &ReservationStore{client: svc.NewClient(tableReservations)},
		Spending: &SpendingStore{
			budgets:      svc.NewClient(tableSpendingBudgets),
			reservations: svc.NewClient(tableSpendingReservations),
		},
		Usage: &UsageMeter{client: svc.NewClient(tableUsageEvents)},
	}, nil
}

// Close is a deliberate no-op: Table Storage is a stateless HTTP service, so there is
// no connection to release. Reopening the same DSN reads all committed state straight
// back — the scale-to-zero property.
func (s *Stores) Close() error { return nil }

// --- shared HTTP-status classification over azcore.ResponseError ---

func statusCode(err error) (int, bool) {
	var re *azcore.ResponseError
	if errors.As(err, &re) {
		return re.StatusCode, true
	}
	return 0, false
}

// isNotFound reports a 404 (entity absent).
func isNotFound(err error) bool { c, ok := statusCode(err); return ok && c == 404 }

// isPreconditionFailed reports a 412 (IfMatch ETag no longer current — a lost CAS race).
func isPreconditionFailed(err error) bool { c, ok := statusCode(err); return ok && c == 412 }

// isConflict reports a 409 (AddEntity against an existing PartitionKey+RowKey).
func isConflict(err error) bool { c, ok := statusCode(err); return ok && c == 409 }

// isTableAlreadyExists reports the CreateTable 409 (TableAlreadyExists) that
// provisioning ignores.
func isTableAlreadyExists(err error) bool {
	if c, ok := statusCode(err); ok && c == 409 {
		return true
	}
	return err != nil && strings.Contains(err.Error(), "TableAlreadyExists")
}

// etagPtr wraps a stored ETag string as the *azcore.ETag aztables' IfMatch takes.
func etagPtr(etag string) *azcore.ETag {
	e := azcore.ETag(etag)
	return &e
}
