package sql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/3dl-dev/freerouter/metering/internal/identity"
)

// KeyStore is the durable identity.KeyStore: API keys stored as SHA-256 hashes in a
// SQL row. Auth is stateless per request — every Resolve re-reads the row — so a
// restarted, scaled-from-zero process authenticates exactly the keys a previous
// process minted.
type KeyStore struct {
	db *sql.DB
	d  Dialect
}

var _ identity.KeyStore = (*KeyStore)(nil)

const keyCols = `token_hash, account_id, parent_account_id, role, daily_budget, monthly_budget, rpm, tpm, created_at, revoked, revoked_at`

func (s *KeyStore) rebind(q string) string { return rebind(s.d, q) }

func scanKey(sc scanner) (identity.KeyRecord, error) {
	var (
		r         identity.KeyRecord
		role      string
		createdAt string
		revoked   int64
		revokedAt sql.NullString
	)
	if err := sc.Scan(&r.TokenHash, &r.AccountID, &r.ParentAccountID, &role,
		&r.DailyBudget, &r.MonthlyBudget, &r.RPM, &r.TPM, &createdAt, &revoked, &revokedAt); err != nil {
		return identity.KeyRecord{}, err
	}
	r.Role = identity.Role(role)
	r.Revoked = revoked != 0
	if createdAt != "" {
		if t, err := time.Parse(rfc3339Nano, createdAt); err == nil {
			r.CreatedAt = t
		}
	}
	if revokedAt.Valid && revokedAt.String != "" {
		if t, err := time.Parse(rfc3339Nano, revokedAt.String); err == nil {
			r.RevokedAt = &t
		}
	}
	return r, nil
}

// Lookup implements identity.KeyStore. ErrKeyNotFound if absent; ErrKeyRevoked if revoked.
func (s *KeyStore) Lookup(ctx context.Context, tokenHash string) (identity.KeyRecord, error) {
	row := s.db.QueryRowContext(ctx, s.rebind(`SELECT `+keyCols+` FROM keys WHERE token_hash = ?`), tokenHash)
	r, err := scanKey(row)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.KeyRecord{}, identity.ErrKeyNotFound
	}
	if err != nil {
		return identity.KeyRecord{}, err
	}
	if r.Revoked {
		return identity.KeyRecord{}, identity.ErrKeyRevoked
	}
	return r, nil
}

// ListByAccount implements identity.KeyStore: every key (revoked included) for the account.
func (s *KeyStore) ListByAccount(ctx context.Context, accountID string) ([]identity.KeyRecord, error) {
	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT `+keyCols+` FROM keys WHERE account_id = ?`), accountID)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: list keys by account: %w", err)
	}
	defer rows.Close()
	var out []identity.KeyRecord
	for rows.Next() {
		r, err := scanKey(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlstore: scan key: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlstore: list keys rows: %w", err)
	}
	return out, nil
}

// Revoke implements identity.KeyStore: marks the key revoked (one-way). ErrKeyNotFound if absent.
func (s *KeyStore) Revoke(ctx context.Context, tokenHash string) error {
	revokedAt := time.Now().UTC().Format(rfc3339Nano)
	res, err := s.db.ExecContext(ctx, s.rebind(`UPDATE keys SET revoked = 1, revoked_at = ? WHERE token_hash = ?`), revokedAt, tokenHash)
	if err != nil {
		return fmt.Errorf("sqlstore: revoke key: %w", err)
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return identity.ErrKeyNotFound
	}
	return nil
}

// Delete implements identity.KeyStore: hard-removes the key. ErrKeyNotFound if absent.
func (s *KeyStore) Delete(ctx context.Context, tokenHash string) error {
	res, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM keys WHERE token_hash = ?`), tokenHash)
	if err != nil {
		return fmt.Errorf("sqlstore: delete key: %w", err)
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return identity.ErrKeyNotFound
	}
	return nil
}

// Create implements identity.KeyStore. ErrKeyExists on a duplicate token hash.
func (s *KeyStore) Create(ctx context.Context, record identity.KeyRecord) error {
	var revokedAt any
	if record.RevokedAt != nil {
		revokedAt = record.RevokedAt.UTC().Format(rfc3339Nano)
	}
	var createdAt string
	if !record.CreatedAt.IsZero() {
		createdAt = record.CreatedAt.UTC().Format(rfc3339Nano)
	}
	_, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO keys (`+keyCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		record.TokenHash, record.AccountID, record.ParentAccountID, string(record.Role),
		record.DailyBudget, record.MonthlyBudget, record.RPM, record.TPM, createdAt, boolToInt(record.Revoked), revokedAt)
	if err != nil {
		if s.d.IsUniqueViolation(err) {
			return identity.ErrKeyExists
		}
		return fmt.Errorf("sqlstore: create key: %w", err)
	}
	return nil
}
