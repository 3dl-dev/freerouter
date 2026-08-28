package prefstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	_ "modernc.org/sqlite" // pure-Go SQLite driver (registers "sqlite") — same driver descstore/metering use

	"github.com/3dl-dev/freerouter/internal/core"
)

// sqliteStore is the durable product-preference store over a single SQLite file. It opens its
// own connection to the SAME file the meter's SQLite backend uses (one physical store per
// deployment) and owns exactly TWO tables — account_settings and key_meta — beside the metering
// library's meter tables and descstore's provider_descriptors. The connection mirrors
// descstore/metering's SQLite settings (single serialized connection with a busy timeout) so the
// handles on the one file never race a "database is locked".
type sqliteStore struct {
	db *sql.DB
}

const sqliteSchema = `
CREATE TABLE IF NOT EXISTS account_settings (
	account_id    TEXT PRIMARY KEY,          -- metering-library account id (the product-preference owner)
	settings_json TEXT NOT NULL,             -- core.AccountSettings as JSON (provider prefs + data policy); NO balance/tenant
	updated_at    TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS key_meta (
	token_hash TEXT PRIMARY KEY,             -- key's NON-SECRET token hash (the metering library owns the key itself)
	meta_json  TEXT NOT NULL,                -- core.KeyMeta as JSON (display name + created_at); a UX label, never the key
	updated_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS presets (
	account_id  TEXT NOT NULL,               -- metering-library account id (the preset owner)
	slug        TEXT NOT NULL,               -- account-unique preset slug (the @preset/<slug> reference)
	preset_json TEXT NOT NULL,               -- core.Preset as JSON (model + params + system + provider prefs); NO balance/tenant
	updated_at  TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (account_id, slug)
);
`

// openSQLite opens (creating if absent) the product-preference tables in the SQLite file at path
// and returns the durable store. busy_timeout lets freerouter's product connection wait out the
// meter's write lock on the shared file rather than failing; MaxOpenConns(1) serializes this
// handle's own writes.
func openSQLite(path string) (*sqliteStore, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("prefstore: open sqlite %q: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(context.Background(), sqliteSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("prefstore: apply sqlite schema: %w", err)
	}
	return &sqliteStore{db: db}, nil
}

func (s *sqliteStore) GetSettings(ctx context.Context, accountID string) (core.AccountSettings, error) {
	var blob string
	err := s.db.QueryRowContext(ctx,
		`SELECT settings_json FROM account_settings WHERE account_id = ?`, accountID).Scan(&blob)
	if err == sql.ErrNoRows {
		return core.AccountSettings{}, nil // a missing record is the zero value, not an error
	}
	if err != nil {
		return core.AccountSettings{}, fmt.Errorf("prefstore: sqlite get settings %q: %w", accountID, err)
	}
	return unmarshalSettings(blob)
}

func (s *sqliteStore) PutSettings(ctx context.Context, accountID string, st core.AccountSettings) error {
	blob, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("prefstore: marshal settings %q: %w", accountID, err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO account_settings (account_id, settings_json, updated_at)
		 VALUES (?, ?, datetime('now'))
		 ON CONFLICT(account_id) DO UPDATE SET settings_json = excluded.settings_json, updated_at = excluded.updated_at`,
		accountID, string(blob))
	if err != nil {
		return fmt.Errorf("prefstore: sqlite put settings %q: %w", accountID, err)
	}
	return nil
}

func (s *sqliteStore) SetKeyMeta(ctx context.Context, tokenHash string, m core.KeyMeta) error {
	blob, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("prefstore: marshal key meta: %w", err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO key_meta (token_hash, meta_json, updated_at)
		 VALUES (?, ?, datetime('now'))
		 ON CONFLICT(token_hash) DO UPDATE SET meta_json = excluded.meta_json, updated_at = excluded.updated_at`,
		tokenHash, string(blob))
	if err != nil {
		return fmt.Errorf("prefstore: sqlite set key meta: %w", err)
	}
	return nil
}

func (s *sqliteStore) KeyMeta(ctx context.Context, tokenHash string) (core.KeyMeta, bool, error) {
	var blob string
	err := s.db.QueryRowContext(ctx,
		`SELECT meta_json FROM key_meta WHERE token_hash = ?`, tokenHash).Scan(&blob)
	if err == sql.ErrNoRows {
		return core.KeyMeta{}, false, nil
	}
	if err != nil {
		return core.KeyMeta{}, false, fmt.Errorf("prefstore: sqlite get key meta: %w", err)
	}
	m, err := unmarshalKeyMeta(blob)
	if err != nil {
		return core.KeyMeta{}, false, err
	}
	return m, true, nil
}

func (s *sqliteStore) DeleteKeyMeta(ctx context.Context, tokenHash string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM key_meta WHERE token_hash = ?`, tokenHash); err != nil {
		return fmt.Errorf("prefstore: sqlite delete key meta: %w", err)
	}
	return nil
}

func (s *sqliteStore) ListPresets(ctx context.Context, accountID string) ([]core.Preset, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT preset_json FROM presets WHERE account_id = ? ORDER BY slug`, accountID)
	if err != nil {
		return nil, fmt.Errorf("prefstore: sqlite list presets %q: %w", accountID, err)
	}
	defer rows.Close()
	var out []core.Preset
	for rows.Next() {
		var blob string
		if err := rows.Scan(&blob); err != nil {
			return nil, fmt.Errorf("prefstore: sqlite scan preset %q: %w", accountID, err)
		}
		p, err := unmarshalPreset(blob)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *sqliteStore) GetPreset(ctx context.Context, accountID, slug string) (core.Preset, bool, error) {
	var blob string
	err := s.db.QueryRowContext(ctx,
		`SELECT preset_json FROM presets WHERE account_id = ? AND slug = ?`, accountID, slug).Scan(&blob)
	if err == sql.ErrNoRows {
		return core.Preset{}, false, nil
	}
	if err != nil {
		return core.Preset{}, false, fmt.Errorf("prefstore: sqlite get preset %q/%q: %w", accountID, slug, err)
	}
	p, err := unmarshalPreset(blob)
	if err != nil {
		return core.Preset{}, false, err
	}
	return p, true, nil
}

func (s *sqliteStore) PutPreset(ctx context.Context, accountID string, p core.Preset) error {
	blob, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("prefstore: marshal preset %q/%q: %w", accountID, p.Slug, err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO presets (account_id, slug, preset_json, updated_at)
		 VALUES (?, ?, ?, datetime('now'))
		 ON CONFLICT(account_id, slug) DO UPDATE SET preset_json = excluded.preset_json, updated_at = excluded.updated_at`,
		accountID, p.Slug, string(blob))
	if err != nil {
		return fmt.Errorf("prefstore: sqlite put preset %q/%q: %w", accountID, p.Slug, err)
	}
	return nil
}

func (s *sqliteStore) DeletePreset(ctx context.Context, accountID, slug string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM presets WHERE account_id = ? AND slug = ?`, accountID, slug); err != nil {
		return fmt.Errorf("prefstore: sqlite delete preset %q/%q: %w", accountID, slug, err)
	}
	return nil
}

func (s *sqliteStore) Close() error { return s.db.Close() }

// unmarshalSettings / unmarshalKeyMeta decode a stored JSON blob back into the product type.
// Shared by every SQL backend (the blob shape is identical across SQLite and Postgres).
func unmarshalSettings(blob string) (core.AccountSettings, error) {
	var st core.AccountSettings
	if err := json.Unmarshal([]byte(blob), &st); err != nil {
		return core.AccountSettings{}, fmt.Errorf("prefstore: unmarshal stored settings: %w", err)
	}
	return st, nil
}

func unmarshalKeyMeta(blob string) (core.KeyMeta, error) {
	var m core.KeyMeta
	if err := json.Unmarshal([]byte(blob), &m); err != nil {
		return core.KeyMeta{}, fmt.Errorf("prefstore: unmarshal stored key meta: %w", err)
	}
	return m, nil
}

func unmarshalPreset(blob string) (core.Preset, error) {
	var p core.Preset
	if err := json.Unmarshal([]byte(blob), &p); err != nil {
		return core.Preset{}, fmt.Errorf("prefstore: unmarshal stored preset: %w", err)
	}
	return p, nil
}
