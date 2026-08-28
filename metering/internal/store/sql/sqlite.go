package sql

import (
	"context"
	"database/sql"
	"strings"
)

// sqliteDialect targets the pure-Go modernc.org/sqlite driver. "?" placeholders, no
// FOR UPDATE (the immediate-mode transaction holds the single file write lock), and
// a read-then-delete reservation claim inside one transaction.
type sqliteDialect struct{}

func (sqliteDialect) Driver() string         { return "sqlite" }
func (sqliteDialect) Placeholder(int) string { return "?" }
func (sqliteDialect) LockClause() string     { return "" }

// IsUniqueViolation matches the modernc driver's constraint-failure message without
// importing its error type.
func (sqliteDialect) IsUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "PRIMARY KEY constraint failed")
}

// ClaimReservation reads then deletes the row inside one BEGIN IMMEDIATE transaction.
// A concurrent claimer that lost the race scans no row (sql.ErrNoRows).
func (sqliteDialect) ClaimReservation(ctx context.Context, db *sql.DB, cols, id string, scan func(scanner) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	row := tx.QueryRowContext(ctx, `SELECT `+cols+` FROM balance_reservations WHERE id = ?`, id)
	if err := scan(row); err != nil {
		return err // sql.ErrNoRows propagates; tx rolls back
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM balance_reservations WHERE id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (sqliteDialect) Schema() string { return sqliteSchema }

const sqliteSchema = `
CREATE TABLE IF NOT EXISTS keys (
	token_hash        TEXT PRIMARY KEY,
	account_id        TEXT NOT NULL,
	parent_account_id TEXT NOT NULL DEFAULT '',
	role              TEXT NOT NULL DEFAULT '',
	daily_budget      INTEGER NOT NULL DEFAULT 0,
	monthly_budget    INTEGER NOT NULL DEFAULT 0,
	rpm               INTEGER NOT NULL DEFAULT 0,
	tpm               INTEGER NOT NULL DEFAULT 0,
	created_at        TEXT NOT NULL DEFAULT '',
	revoked           INTEGER NOT NULL DEFAULT 0,
	revoked_at        TEXT
);
CREATE INDEX IF NOT EXISTS keys_by_account ON keys(account_id);

CREATE TABLE IF NOT EXISTS accounts (
	account_id         TEXT PRIMARY KEY,
	parent_account_id  TEXT NOT NULL DEFAULT '',
	billing_provider   TEXT,           -- NULL = inherit up; non-NULL = billing terminus
	spending_floor     INTEGER,        -- NULL = inherit from terminus
	credit_limit_micro INTEGER NOT NULL DEFAULT 0,
	disabled           INTEGER NOT NULL DEFAULT 0,
	created_at         TEXT NOT NULL DEFAULT '',
	updated_at         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS accounts_by_parent ON accounts(parent_account_id);

CREATE TABLE IF NOT EXISTS balances (
	account_id    TEXT PRIMARY KEY,
	balance_micro INTEGER NOT NULL DEFAULT 0,
	version       INTEGER NOT NULL DEFAULT 1   -- ETag source (stringified)
);

CREATE TABLE IF NOT EXISTS balance_reservations (
	id                   TEXT PRIMARY KEY,
	billing_account_id   TEXT NOT NULL,
	estimated_cost_micro INTEGER NOT NULL,
	created_at           TEXT NOT NULL,
	ttl_nanos            INTEGER NOT NULL DEFAULT 0
);

-- applied_references records the idempotency reference of every reference-keyed
-- balance mutation (money-in Credit / money-out Debit). A row is inserted in the SAME
-- transaction as the balance UPDATE, so a repeated reference is an atomic no-op that
-- survives a restart — exactly-once against a webhook redelivery or a retried payout.
CREATE TABLE IF NOT EXISTS applied_references (
	account_id TEXT NOT NULL,
	reference  TEXT NOT NULL,
	PRIMARY KEY (account_id, reference)
);

CREATE TABLE IF NOT EXISTS spending_budgets (
	pk          TEXT NOT NULL,
	rk          TEXT NOT NULL,
	value_micro INTEGER NOT NULL,
	version     INTEGER NOT NULL DEFAULT 1,   -- ETag source (stringified)
	PRIMARY KEY (pk, rk)
);

CREATE TABLE IF NOT EXISTS spending_reservations (
	id             TEXT PRIMARY KEY,
	key_hash       TEXT NOT NULL,
	daily_rk       TEXT NOT NULL DEFAULT '',
	monthly_rk     TEXT NOT NULL DEFAULT '',
	daily_etag     TEXT NOT NULL DEFAULT '',
	monthly_etag   TEXT NOT NULL DEFAULT '',
	estimated_cost REAL NOT NULL DEFAULT 0,
	created_at     TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS usage_events (
	seq           INTEGER PRIMARY KEY AUTOINCREMENT,
	generation_id TEXT NOT NULL DEFAULT '',
	account_id    TEXT NOT NULL DEFAULT '',
	timestamp     TEXT NOT NULL DEFAULT '',
	event_json    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS usage_by_generation ON usage_events(generation_id);
CREATE INDEX IF NOT EXISTS usage_by_account ON usage_events(account_id);
`
