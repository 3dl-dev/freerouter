package descstore

import (
	"context"
	"database/sql"
	"fmt"

	_ "github.com/jackc/pgx/v5/stdlib" // pgx database/sql driver (registers "pgx") — same driver forge's pgstore uses

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// pgStore is the durable descriptor catalog over Postgres. It opens its own database/sql
// handle to the SAME database the meter's Postgres backend uses (one physical store per
// deployment) and owns exactly ONE table — provider_descriptors — beside the metering library's meter
// tables. Onboarding bundles are stored as jsonb; the descriptor schema carries no metering
// field, so a stored row is a pure translator by construction.
type pgStore struct {
	db *sql.DB
}

const pgSchema = `
CREATE TABLE IF NOT EXISTS provider_descriptors (
	vendor          TEXT PRIMARY KEY,
	onboarding_json JSONB NOT NULL,
	updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
`

func openPostgres(dsn string) (*pgStore, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("descstore: open postgres: %w", err)
	}
	if err := db.PingContext(context.Background()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("descstore: ping postgres: %w", err)
	}
	if _, err := db.ExecContext(context.Background(), pgSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("descstore: apply postgres schema: %w", err)
	}
	// Additive, backward-compatible migration: Postgres has native ADD COLUMN IF NOT EXISTS,
	// so bringing an existing provider_descriptors table up to carry the nullable owner_tenant
	// column is a one-liner, idempotent and safe against a table another writer created. Existing
	// rows default to NULL (unowned); the descriptor bundle Put/List round-trip is untouched.
	if _, err := db.ExecContext(context.Background(),
		`ALTER TABLE provider_descriptors ADD COLUMN IF NOT EXISTS owner_tenant TEXT`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("descstore: postgres add owner_tenant column: %w", err)
	}
	return &pgStore{db: db}, nil
}

func (s *pgStore) Put(ctx context.Context, onb adapter.Onboarding) error {
	vendor, blob, err := marshalOnboarding(onb)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO provider_descriptors (vendor, onboarding_json, updated_at)
		 VALUES ($1, $2, now())
		 ON CONFLICT (vendor) DO UPDATE SET onboarding_json = EXCLUDED.onboarding_json, updated_at = EXCLUDED.updated_at`,
		vendor, string(blob))
	if err != nil {
		return fmt.Errorf("descstore: postgres put %q: %w", vendor, err)
	}
	return nil
}

func (s *pgStore) List(ctx context.Context) ([]adapter.Onboarding, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT onboarding_json::text FROM provider_descriptors ORDER BY vendor`)
	if err != nil {
		return nil, fmt.Errorf("descstore: postgres list: %w", err)
	}
	defer rows.Close()
	out, err := scanOnboardings(rows)
	if err != nil {
		return nil, err
	}
	return out, rows.Err()
}

func (s *pgStore) SetOwner(ctx context.Context, vendor, ownerTenant string) error {
	var owner any // NULL when clearing ownership
	if ownerTenant != "" {
		owner = ownerTenant
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE provider_descriptors SET owner_tenant = $1 WHERE vendor = $2`, owner, vendor)
	if err != nil {
		return fmt.Errorf("descstore: postgres set owner %q: %w", vendor, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("descstore: postgres set owner rows %q: %w", vendor, err)
	}
	if n == 0 {
		return fmt.Errorf("descstore: set owner: no descriptor stored under vendor %q", vendor)
	}
	return nil
}

func (s *pgStore) OwnerOf(ctx context.Context, vendor string) (string, bool, error) {
	var owner sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT owner_tenant FROM provider_descriptors WHERE vendor = $1`, vendor).Scan(&owner)
	if err == sql.ErrNoRows {
		return "", false, fmt.Errorf("descstore: owner-of: no descriptor stored under vendor %q", vendor)
	}
	if err != nil {
		return "", false, fmt.Errorf("descstore: postgres owner-of %q: %w", vendor, err)
	}
	if !owner.Valid || owner.String == "" {
		return "", false, nil
	}
	return owner.String, true, nil
}

func (s *pgStore) ListByOwner(ctx context.Context, ownerTenant string) ([]adapter.Onboarding, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT onboarding_json::text FROM provider_descriptors WHERE owner_tenant = $1 ORDER BY vendor`, ownerTenant)
	if err != nil {
		return nil, fmt.Errorf("descstore: postgres list-by-owner: %w", err)
	}
	defer rows.Close()
	out, err := scanOnboardings(rows)
	if err != nil {
		return nil, err
	}
	return out, rows.Err()
}

func (s *pgStore) Close() error { return s.db.Close() }
