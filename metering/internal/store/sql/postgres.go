package sql

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"github.com/jackc/pgx/v5/pgconn"
)

// postgresDialect targets the pure-Go github.com/jackc/pgx/v5/stdlib driver. "$n"
// placeholders, "FOR UPDATE" locked reads, and a single-statement DELETE ...
// RETURNING reservation claim.
type postgresDialect struct{}

func (postgresDialect) Driver() string     { return "pgx" }
func (postgresDialect) LockClause() string { return " FOR UPDATE" }

func (postgresDialect) Placeholder(n int) string { return "$" + strconv.Itoa(n) }

// IsUniqueViolation matches the driver's typed error (SQLSTATE 23505).
func (postgresDialect) IsUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return false
}

// ClaimReservation reads and removes the row in one atomic DELETE ... RETURNING
// statement; a concurrent claimer that lost the race scans no row (sql.ErrNoRows).
func (postgresDialect) ClaimReservation(ctx context.Context, db *sql.DB, cols, id string, scan func(scanner) error) error {
	row := db.QueryRowContext(ctx,
		`DELETE FROM balance_reservations WHERE id = $1 RETURNING `+cols, id)
	return scan(row)
}

func (postgresDialect) Schema() string { return postgresSchema }

const postgresSchema = `
CREATE TABLE IF NOT EXISTS keys (
	token_hash        TEXT PRIMARY KEY,
	account_id        TEXT NOT NULL,
	parent_account_id TEXT NOT NULL DEFAULT '',
	role              TEXT NOT NULL DEFAULT '',
	daily_budget      BIGINT NOT NULL DEFAULT 0,
	monthly_budget    BIGINT NOT NULL DEFAULT 0,
	rpm               BIGINT NOT NULL DEFAULT 0,
	tpm               BIGINT NOT NULL DEFAULT 0,
	created_at        TEXT NOT NULL DEFAULT '',
	revoked           BIGINT NOT NULL DEFAULT 0,
	revoked_at        TEXT
);
CREATE INDEX IF NOT EXISTS keys_by_account ON keys(account_id);

CREATE TABLE IF NOT EXISTS accounts (
	account_id         TEXT PRIMARY KEY,
	parent_account_id  TEXT NOT NULL DEFAULT '',
	billing_provider   TEXT,           -- NULL = inherit up; non-NULL = billing terminus
	spending_floor     BIGINT,         -- NULL = inherit from terminus
	credit_limit_micro BIGINT NOT NULL DEFAULT 0,
	disabled           BIGINT NOT NULL DEFAULT 0,
	created_at         TEXT NOT NULL DEFAULT '',
	updated_at         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS accounts_by_parent ON accounts(parent_account_id);

CREATE TABLE IF NOT EXISTS balances (
	account_id    TEXT PRIMARY KEY,
	balance_micro BIGINT NOT NULL DEFAULT 0,
	version       BIGINT NOT NULL DEFAULT 1   -- ETag source (stringified)
);

CREATE TABLE IF NOT EXISTS balance_reservations (
	id                   TEXT PRIMARY KEY,
	billing_account_id   TEXT NOT NULL,
	estimated_cost_micro BIGINT NOT NULL,
	created_at           TEXT NOT NULL,
	ttl_nanos            BIGINT NOT NULL DEFAULT 0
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
	value_micro BIGINT NOT NULL,
	version     BIGINT NOT NULL DEFAULT 1,   -- ETag source (stringified)
	PRIMARY KEY (pk, rk)
);

CREATE TABLE IF NOT EXISTS spending_reservations (
	id             TEXT PRIMARY KEY,
	key_hash       TEXT NOT NULL,
	daily_rk       TEXT NOT NULL DEFAULT '',
	monthly_rk     TEXT NOT NULL DEFAULT '',
	daily_etag     TEXT NOT NULL DEFAULT '',
	monthly_etag   TEXT NOT NULL DEFAULT '',
	estimated_cost DOUBLE PRECISION NOT NULL DEFAULT 0,
	created_at     TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS usage_events (
	seq           BIGSERIAL PRIMARY KEY,
	generation_id TEXT NOT NULL DEFAULT '',
	account_id    TEXT NOT NULL DEFAULT '',
	timestamp     TEXT NOT NULL DEFAULT '',
	event_json    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS usage_by_generation ON usage_events(generation_id);
CREATE INDEX IF NOT EXISTS usage_by_account ON usage_events(account_id);
`
