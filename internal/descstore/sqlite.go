package descstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	_ "modernc.org/sqlite" // pure-Go SQLite driver (registers "sqlite") — same driver forge's sqlitestore uses

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// sqliteStore is the durable descriptor catalog over a single SQLite file. It opens its own
// connection to the SAME file the meter's SQLite backend uses (one physical store per
// deployment) and owns exactly ONE table — provider_descriptors — beside the metering library's meter
// tables. The connection mirrors forge's sqlitestore settings (single serialized connection
// with a busy timeout) so the two handles on the one file never race a "database is locked".
type sqliteStore struct {
	db *sql.DB
}

const sqliteSchema = `
CREATE TABLE IF NOT EXISTS provider_descriptors (
	vendor          TEXT PRIMARY KEY,          -- ProviderDescriptor.Slug (routing id)
	onboarding_json TEXT NOT NULL,             -- full adapter.Onboarding (descriptor + inline models) as JSON; NO secret
	updated_at      TEXT NOT NULL DEFAULT ''
);
`

// openSQLite opens (creating if absent) the descriptor table in the SQLite file at path and
// returns the durable store. busy_timeout lets freerouter's descriptor connection wait out
// the meter's write lock on the shared file rather than failing; MaxOpenConns(1) serializes
// this handle's own writes.
func openSQLite(path string) (*sqliteStore, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("descstore: open sqlite %q: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(context.Background(), sqliteSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("descstore: apply sqlite schema: %w", err)
	}
	// Additive, backward-compatible migration: bring an existing provider_descriptors table
	// (created by an earlier build, or by the concurrent onboarding writer, without knowledge
	// of ownership) up to carry the NULLABLE owner_tenant column. Existing rows default to
	// NULL (unowned) — the descriptor Put/List round-trip is untouched.
	if err := migrateOwnerColumnSQLite(context.Background(), db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &sqliteStore{db: db}, nil
}

// migrateOwnerColumnSQLite adds the nullable owner_tenant column if the table predates it.
// SQLite has no ADD COLUMN IF NOT EXISTS, so it probes PRAGMA table_info first; the operation
// is idempotent across restarts and safe against a table another writer already created.
func migrateOwnerColumnSQLite(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(provider_descriptors)`)
	if err != nil {
		return fmt.Errorf("descstore: sqlite inspect columns: %w", err)
	}
	defer rows.Close()
	hasOwner := false
	for rows.Next() {
		var (
			cid        int
			name       string
			ctype      string
			notNull    int
			dfltValue  sql.NullString
			primaryKey int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dfltValue, &primaryKey); err != nil {
			return fmt.Errorf("descstore: sqlite scan column info: %w", err)
		}
		if name == "owner_tenant" {
			hasOwner = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("descstore: sqlite column info: %w", err)
	}
	if hasOwner {
		return nil
	}
	if _, err := db.ExecContext(ctx, `ALTER TABLE provider_descriptors ADD COLUMN owner_tenant TEXT`); err != nil {
		return fmt.Errorf("descstore: sqlite add owner_tenant column: %w", err)
	}
	return nil
}

func (s *sqliteStore) Put(ctx context.Context, onb adapter.Onboarding) error {
	vendor, blob, err := marshalOnboarding(onb)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO provider_descriptors (vendor, onboarding_json, updated_at)
		 VALUES (?, ?, datetime('now'))
		 ON CONFLICT(vendor) DO UPDATE SET onboarding_json = excluded.onboarding_json, updated_at = excluded.updated_at`,
		vendor, string(blob))
	if err != nil {
		return fmt.Errorf("descstore: sqlite put %q: %w", vendor, err)
	}
	return nil
}

func (s *sqliteStore) List(ctx context.Context) ([]adapter.Onboarding, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT onboarding_json FROM provider_descriptors ORDER BY vendor`)
	if err != nil {
		return nil, fmt.Errorf("descstore: sqlite list: %w", err)
	}
	defer rows.Close()
	out, err := scanOnboardings(rows)
	if err != nil {
		return nil, err
	}
	return out, rows.Err()
}

func (s *sqliteStore) SetOwner(ctx context.Context, vendor, ownerTenant string) error {
	var owner any // NULL when clearing ownership
	if ownerTenant != "" {
		owner = ownerTenant
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE provider_descriptors SET owner_tenant = ? WHERE vendor = ?`, owner, vendor)
	if err != nil {
		return fmt.Errorf("descstore: sqlite set owner %q: %w", vendor, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("descstore: sqlite set owner rows %q: %w", vendor, err)
	}
	if n == 0 {
		return fmt.Errorf("descstore: set owner: no descriptor stored under vendor %q", vendor)
	}
	return nil
}

func (s *sqliteStore) OwnerOf(ctx context.Context, vendor string) (string, bool, error) {
	var owner sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT owner_tenant FROM provider_descriptors WHERE vendor = ?`, vendor).Scan(&owner)
	if err == sql.ErrNoRows {
		return "", false, fmt.Errorf("descstore: owner-of: no descriptor stored under vendor %q", vendor)
	}
	if err != nil {
		return "", false, fmt.Errorf("descstore: sqlite owner-of %q: %w", vendor, err)
	}
	if !owner.Valid || owner.String == "" {
		return "", false, nil
	}
	return owner.String, true, nil
}

func (s *sqliteStore) ListByOwner(ctx context.Context, ownerTenant string) ([]adapter.Onboarding, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT onboarding_json FROM provider_descriptors WHERE owner_tenant = ? ORDER BY vendor`, ownerTenant)
	if err != nil {
		return nil, fmt.Errorf("descstore: sqlite list-by-owner: %w", err)
	}
	defer rows.Close()
	out, err := scanOnboardings(rows)
	if err != nil {
		return nil, err
	}
	return out, rows.Err()
}

func (s *sqliteStore) Close() error { return s.db.Close() }

// marshalOnboarding validates the bundle carries a routing slug and renders it to JSON. The
// descriptor schema (schema.go) has no metering field to marshal, so the stored blob is a
// pure translator by construction.
func marshalOnboarding(onb adapter.Onboarding) (vendor string, blob []byte, err error) {
	vendor = onb.Provider.Slug
	if vendor == "" {
		return "", nil, fmt.Errorf("descstore: onboarding bundle has no provider slug")
	}
	blob, err = json.Marshal(onb)
	if err != nil {
		return "", nil, fmt.Errorf("descstore: marshal onboarding %q: %w", vendor, err)
	}
	return vendor, blob, nil
}

// rowScanner is the read surface shared by *sql.Rows across both SQL backends.
type rowScanner interface {
	Next() bool
	Scan(dest ...any) error
}

// scanOnboardings decodes each onboarding_json column into an adapter.Onboarding.
func scanOnboardings(rows rowScanner) ([]adapter.Onboarding, error) {
	var out []adapter.Onboarding
	for rows.Next() {
		var blob string
		if err := rows.Scan(&blob); err != nil {
			return nil, fmt.Errorf("descstore: scan row: %w", err)
		}
		var onb adapter.Onboarding
		if err := json.Unmarshal([]byte(blob), &onb); err != nil {
			return nil, fmt.Errorf("descstore: unmarshal stored onboarding: %w", err)
		}
		out = append(out, onb)
	}
	return out, nil
}
