package prefstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	_ "github.com/jackc/pgx/v5/stdlib" // pgx database/sql driver (registers "pgx") — same driver descstore/metering use

	"github.com/3dl-dev/freerouter/internal/core"
)

// pgStore is the durable product-preference store over Postgres. It opens its own database/sql
// handle to the SAME database the meter's Postgres backend uses (one physical store per
// deployment) and owns exactly TWO tables — account_settings and key_meta — beside the metering
// library's meter tables and descstore's provider_descriptors. The record blobs are stored as
// TEXT (NOT jsonb): the settings blob embeds an account-default `provider` object as a
// json.RawMessage handed verbatim to the routing parser, and JSONB would reserialize it
// (reordering/​respacing keys) — TEXT preserves the exact bytes, matching the SQLite backend so
// every backend round-trips a saved default identically. The blob carries no metering field.
type pgStore struct {
	db *sql.DB
}

const pgSchema = `
CREATE TABLE IF NOT EXISTS account_settings (
	account_id    TEXT PRIMARY KEY,
	settings_json TEXT NOT NULL,
	updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS key_meta (
	token_hash TEXT PRIMARY KEY,
	meta_json  TEXT NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS presets (
	account_id  TEXT NOT NULL,
	slug        TEXT NOT NULL,
	preset_json TEXT NOT NULL,
	updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (account_id, slug)
);
`

func openPostgres(dsn string) (*pgStore, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("prefstore: open postgres: %w", err)
	}
	if err := db.PingContext(context.Background()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("prefstore: ping postgres: %w", err)
	}
	if _, err := db.ExecContext(context.Background(), pgSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("prefstore: apply postgres schema: %w", err)
	}
	return &pgStore{db: db}, nil
}

func (s *pgStore) GetSettings(ctx context.Context, accountID string) (core.AccountSettings, error) {
	var blob string
	err := s.db.QueryRowContext(ctx,
		`SELECT settings_json FROM account_settings WHERE account_id = $1`, accountID).Scan(&blob)
	if err == sql.ErrNoRows {
		return core.AccountSettings{}, nil // a missing record is the zero value, not an error
	}
	if err != nil {
		return core.AccountSettings{}, fmt.Errorf("prefstore: postgres get settings %q: %w", accountID, err)
	}
	return unmarshalSettings(blob)
}

func (s *pgStore) PutSettings(ctx context.Context, accountID string, st core.AccountSettings) error {
	blob, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("prefstore: marshal settings %q: %w", accountID, err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO account_settings (account_id, settings_json, updated_at)
		 VALUES ($1, $2, now())
		 ON CONFLICT (account_id) DO UPDATE SET settings_json = EXCLUDED.settings_json, updated_at = EXCLUDED.updated_at`,
		accountID, string(blob))
	if err != nil {
		return fmt.Errorf("prefstore: postgres put settings %q: %w", accountID, err)
	}
	return nil
}

func (s *pgStore) SetKeyMeta(ctx context.Context, tokenHash string, m core.KeyMeta) error {
	blob, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("prefstore: marshal key meta: %w", err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO key_meta (token_hash, meta_json, updated_at)
		 VALUES ($1, $2, now())
		 ON CONFLICT (token_hash) DO UPDATE SET meta_json = EXCLUDED.meta_json, updated_at = EXCLUDED.updated_at`,
		tokenHash, string(blob))
	if err != nil {
		return fmt.Errorf("prefstore: postgres set key meta: %w", err)
	}
	return nil
}

func (s *pgStore) KeyMeta(ctx context.Context, tokenHash string) (core.KeyMeta, bool, error) {
	var blob string
	err := s.db.QueryRowContext(ctx,
		`SELECT meta_json FROM key_meta WHERE token_hash = $1`, tokenHash).Scan(&blob)
	if err == sql.ErrNoRows {
		return core.KeyMeta{}, false, nil
	}
	if err != nil {
		return core.KeyMeta{}, false, fmt.Errorf("prefstore: postgres get key meta: %w", err)
	}
	m, err := unmarshalKeyMeta(blob)
	if err != nil {
		return core.KeyMeta{}, false, err
	}
	return m, true, nil
}

func (s *pgStore) DeleteKeyMeta(ctx context.Context, tokenHash string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM key_meta WHERE token_hash = $1`, tokenHash); err != nil {
		return fmt.Errorf("prefstore: postgres delete key meta: %w", err)
	}
	return nil
}

func (s *pgStore) ListPresets(ctx context.Context, accountID string) ([]core.Preset, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT preset_json FROM presets WHERE account_id = $1 ORDER BY slug`, accountID)
	if err != nil {
		return nil, fmt.Errorf("prefstore: postgres list presets %q: %w", accountID, err)
	}
	defer rows.Close()
	var out []core.Preset
	for rows.Next() {
		var blob string
		if err := rows.Scan(&blob); err != nil {
			return nil, fmt.Errorf("prefstore: postgres scan preset %q: %w", accountID, err)
		}
		p, err := unmarshalPreset(blob)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *pgStore) GetPreset(ctx context.Context, accountID, slug string) (core.Preset, bool, error) {
	var blob string
	err := s.db.QueryRowContext(ctx,
		`SELECT preset_json FROM presets WHERE account_id = $1 AND slug = $2`, accountID, slug).Scan(&blob)
	if err == sql.ErrNoRows {
		return core.Preset{}, false, nil
	}
	if err != nil {
		return core.Preset{}, false, fmt.Errorf("prefstore: postgres get preset %q/%q: %w", accountID, slug, err)
	}
	p, err := unmarshalPreset(blob)
	if err != nil {
		return core.Preset{}, false, err
	}
	return p, true, nil
}

func (s *pgStore) PutPreset(ctx context.Context, accountID string, p core.Preset) error {
	blob, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("prefstore: marshal preset %q/%q: %w", accountID, p.Slug, err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO presets (account_id, slug, preset_json, updated_at)
		 VALUES ($1, $2, $3, now())
		 ON CONFLICT (account_id, slug) DO UPDATE SET preset_json = EXCLUDED.preset_json, updated_at = EXCLUDED.updated_at`,
		accountID, p.Slug, string(blob))
	if err != nil {
		return fmt.Errorf("prefstore: postgres put preset %q/%q: %w", accountID, p.Slug, err)
	}
	return nil
}

func (s *pgStore) DeletePreset(ctx context.Context, accountID, slug string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM presets WHERE account_id = $1 AND slug = $2`, accountID, slug); err != nil {
		return fmt.Errorf("prefstore: postgres delete preset %q/%q: %w", accountID, slug, err)
	}
	return nil
}

func (s *pgStore) Close() error { return s.db.Close() }
