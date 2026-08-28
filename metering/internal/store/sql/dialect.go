// Package sql is the metering library's ONE durable store implementation over
// database/sql, serving BOTH SQLite and Postgres. Forge shipped two line-for-line
// parallel stores (sqlitestore + pgstore); this collapses them into a single set of
// store types parameterized by a small Dialect that captures the only real
// differences between the two databases:
//
//   - Placeholder syntax (? vs $n),
//   - the locked-read clause on a balance CAS ("" for SQLite's BEGIN IMMEDIATE write
//     lock vs " FOR UPDATE" for Postgres row locks),
//   - the atomic reservation claim (SQLite reads-then-deletes inside one immediate
//     transaction; Postgres uses a single DELETE ... RETURNING),
//   - the per-dialect DDL (INTEGER/AUTOINCREMENT/REAL vs BIGINT/BIGSERIAL/DOUBLE
//     PRECISION),
//   - and unique-violation detection (SQLite message match vs Postgres SQLSTATE).
//
// Every mutating money-path method runs its read-check-write inside one transaction,
// so the ETag/version CAS and the reservation claim are atomic on both backends —
// exactly the optimistic-concurrency semantics the Memory backend proves.
//
// Extraction invariant: this package imports only the standard library and the DB
// drivers (modernc.org/sqlite, github.com/jackc/pgx/v5), never the freerouter tree.
package sql

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"
)

// rfc3339Nano is the wire format for every timestamp column (parsed/formatted
// identically across both backends so the scan code is shared).
const rfc3339Nano = time.RFC3339Nano

// scanner is the read side shared by *sql.Row and *sql.Rows.
type scanner interface{ Scan(dest ...any) error }

// Dialect captures the per-database differences the unified store branches on. Two
// implementations exist: sqliteDialect and postgresDialect.
type Dialect interface {
	// Driver is the database/sql driver name ("sqlite" / "pgx").
	Driver() string
	// Placeholder returns the bind placeholder for the n-th argument (1-based):
	// "?" for SQLite (n ignored), "$n" for Postgres.
	Placeholder(n int) string
	// LockClause is appended to a balance SELECT to take a write lock before the
	// ETag check: "" for SQLite (the immediate-mode transaction already holds the
	// file write lock), " FOR UPDATE" for Postgres row-level locks.
	LockClause() string
	// Schema is the full idempotent DDL (CREATE TABLE IF NOT EXISTS ...) in this
	// dialect's types, applied on every Open.
	Schema() string
	// IsUniqueViolation reports whether err is a UNIQUE/PRIMARY KEY constraint
	// violation (used to map INSERT races onto the domain "already exists" errors).
	IsUniqueViolation(err error) bool
	// ClaimReservation atomically loads-and-deletes the balance_reservations row with
	// the given id, invoking scan on the resulting row. SQLite runs SELECT+DELETE in
	// one immediate transaction; Postgres runs a single DELETE ... RETURNING. Returns
	// sql.ErrNoRows (via scan) when no row exists — the TOCTOU guard: only one of two
	// concurrent claimers gets the row, so a settle can never double-spend.
	ClaimReservation(ctx context.Context, db *sql.DB, cols, id string, scan func(scanner) error) error
}

// rebind rewrites a query written with "?" placeholders into the dialect's syntax.
// Queries in this package contain no literal "?" outside placeholders.
func rebind(d Dialect, query string) string {
	if _, ok := d.(sqliteDialect); ok {
		return query // "?" is already SQLite's placeholder
	}
	var b strings.Builder
	b.Grow(len(query) + 8)
	n := 0
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			n++
			b.WriteString(d.Placeholder(n))
			continue
		}
		b.WriteByte(query[i])
	}
	return b.String()
}

func etagStr(version int64) string { return strconv.FormatInt(version, 10) }

// nullStringPtr renders a *string as a NULLable column value (nil → SQL NULL).
func nullStringPtr(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

// nullInt64Ptr renders a *int64 as a NULLable column value (nil → SQL NULL).
func nullInt64Ptr(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func boolToInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
