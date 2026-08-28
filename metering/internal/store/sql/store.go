package sql

import (
	"context"
	"database/sql"
	"fmt"

	_ "github.com/jackc/pgx/v5/stdlib" // pgx database/sql driver (registers "pgx")
	_ "modernc.org/sqlite"             // pure-Go SQLite driver (registers "sqlite")
)

// Stores is a shared database/sql handle plus the store implementations wired over
// it. All stores share the one *sql.DB (and therefore, for SQLite, the one file and
// write lock; for Postgres, the one connection pool), so a reserve→settle spanning
// the balance and reservation tables commits as one durable transaction. It exposes
// each domain store interface the metering seam wires: KeyStore, AccountStore,
// BalanceStore, ReservationStore, SpendingStore, and the RecordingMeter (UsageMeter).
type Stores struct {
	db      *sql.DB
	dialect Dialect

	Keys         *KeyStore
	Accounts     *AccountStore
	Balances     *BalanceStore
	Reservations *ReservationStore
	Spending     *SpendingStore
	Usage        *UsageMeter
}

// OpenSQLite opens (creating if absent) the SQLite database file at path, applies the
// schema idempotently, and returns the wired stores. Durability is the point, so
// ":memory:" is intentionally not special-cased. MaxOpenConns is pinned to 1 and
// _txlock=immediate makes every BeginTx take the write lock up front, so the
// money-path read-check-write never races "database is locked" against itself — the
// correct single-node floor for a self-host.
func OpenSQLite(path string) (*Stores, error) {
	dsn := fmt.Sprintf("file:%s?_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: open sqlite %q: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	return wire(db, sqliteDialect{})
}

// OpenPostgres connects to the Postgres database named by dsn (a libpq/pgx URL, e.g.
// "postgres://user:pass@host:5432/db?sslmode=disable"), applies the schema
// idempotently, and returns the wired stores. Unlike SQLite there is no single-writer
// pin: Postgres serves the money-path CAS with row locks (SELECT ... FOR UPDATE) and
// the reservation claim with an atomic DELETE ... RETURNING, so the pool is safe and
// concurrent.
func OpenPostgres(dsn string) (*Stores, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: open postgres: %w", err)
	}
	return wire(db, postgresDialect{})
}

func wire(db *sql.DB, d Dialect) (*Stores, error) {
	if err := db.PingContext(context.Background()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlstore: ping %s: %w", d.Driver(), err)
	}
	if _, err := db.ExecContext(context.Background(), d.Schema()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlstore: apply schema: %w", err)
	}
	s := &Stores{db: db, dialect: d}
	s.Keys = &KeyStore{db: db, d: d}
	s.Accounts = &AccountStore{db: db, d: d}
	s.Balances = &BalanceStore{db: db, d: d}
	s.Reservations = &ReservationStore{db: db, d: d}
	s.Spending = &SpendingStore{db: db, d: d}
	s.Usage = &UsageMeter{db: db, d: d}
	return s, nil
}

// Close closes the underlying database handle. After Close the stores must not be
// used. Reopening the same DSN with OpenSQLite/OpenPostgres reads all committed state
// back.
func (s *Stores) Close() error { return s.db.Close() }
