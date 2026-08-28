package sql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/3dl-dev/freerouter/metering/internal/ledger"
)

// BalanceStore is the durable ledger.BalanceStore: account cash balances in a SQL row
// with a version column as the optimistic-concurrency ETag. Every mutation runs the
// read-check-write inside one transaction that takes the write lock (SQLite's
// immediate-mode BEGIN, or Postgres SELECT ... FOR UPDATE) before the ETag check, so
// the CAS is atomic and the settled balance is on disk the instant Commit returns — a
// restart reads it straight back. The single-pool path only (Pools stays nil).
type BalanceStore struct {
	db *sql.DB
	d  Dialect
}

var _ ledger.BalanceStore = (*BalanceStore)(nil)

func (s *BalanceStore) rebind(q string) string { return rebind(s.d, q) }

// GetBalance implements ledger.BalanceStore (plain, unlocked read).
func (s *BalanceStore) GetBalance(ctx context.Context, accountID string) (ledger.BalanceRecord, error) {
	row := s.db.QueryRowContext(ctx, s.rebind(`SELECT balance_micro, version FROM balances WHERE account_id = ?`), accountID)
	var bal, version int64
	if err := row.Scan(&bal, &version); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ledger.BalanceRecord{}, ledger.ErrBalanceNotFound
		}
		return ledger.BalanceRecord{}, err
	}
	return ledger.BalanceRecord{AccountID: accountID, BalanceMicro: bal, ETag: etagStr(version)}, nil
}

// InitBalance implements ledger.BalanceStore. Errors if a record already exists.
func (s *BalanceStore) InitBalance(ctx context.Context, accountID string, initialMicro int64) error {
	_, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO balances (account_id, balance_micro, version) VALUES (?, ?, 1)`),
		accountID, initialMicro)
	if err != nil {
		if s.d.IsUniqueViolation(err) {
			return fmt.Errorf("ledger: balance already exists for account %q", accountID)
		}
		return fmt.Errorf("sqlstore: init balance: %w", err)
	}
	return nil
}

// mutate runs fn against the current row under one write transaction that locks the
// row, applies the returned new balance, bumps the version, and returns the fresh
// record. It enforces the ETag CAS exactly as the Memory backend does.
func (s *BalanceStore) mutate(ctx context.Context, accountID, etag string,
	fn func(bal int64) (newBal int64, err error),
) (ledger.BalanceRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ledger.BalanceRecord{}, err
	}
	defer tx.Rollback() //nolint:errcheck

	row := tx.QueryRowContext(ctx,
		s.rebind(`SELECT balance_micro, version FROM balances WHERE account_id = ?`+s.d.LockClause()), accountID)
	var bal, version int64
	if err := row.Scan(&bal, &version); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ledger.BalanceRecord{}, ledger.ErrBalanceNotFound
		}
		return ledger.BalanceRecord{}, err
	}
	if etagStr(version) != etag {
		return ledger.BalanceRecord{}, ledger.ErrETagMismatch
	}

	newBal, err := fn(bal)
	if err != nil {
		return ledger.BalanceRecord{}, err
	}
	newVersion := version + 1
	if _, err := tx.ExecContext(ctx,
		s.rebind(`UPDATE balances SET balance_micro = ?, version = ? WHERE account_id = ?`),
		newBal, newVersion, accountID); err != nil {
		return ledger.BalanceRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return ledger.BalanceRecord{}, err
	}
	return ledger.BalanceRecord{AccountID: accountID, BalanceMicro: newBal, ETag: etagStr(newVersion)}, nil
}

// DecrementBalance implements ledger.BalanceStore (single-pool decrement with floor).
func (s *BalanceStore) DecrementBalance(ctx context.Context, accountID string, amountMicro, floor int64, etag string) (ledger.BalanceRecord, error) {
	if amountMicro < 0 {
		return ledger.BalanceRecord{}, fmt.Errorf("ledger: amountMicro must be >= 0, got %d", amountMicro)
	}
	return s.mutate(ctx, accountID, etag, func(bal int64) (int64, error) {
		newValue := bal - amountMicro
		if newValue < floor {
			return 0, ledger.ErrBalanceDepleted
		}
		return newValue, nil
	})
}

// AddBalance implements ledger.BalanceStore.
func (s *BalanceStore) AddBalance(ctx context.Context, accountID string, amountMicro int64, etag string) (ledger.BalanceRecord, error) {
	if amountMicro < 0 {
		return ledger.BalanceRecord{}, fmt.Errorf("ledger: amountMicro must be >= 0, got %d", amountMicro)
	}
	return s.mutate(ctx, accountID, etag, func(bal int64) (int64, error) {
		return bal + amountMicro, nil
	})
}

// AddBalanceRef implements ledger.BalanceStore (reference-idempotent credit).
func (s *BalanceStore) AddBalanceRef(ctx context.Context, accountID string, amountMicro int64, reference, etag string) (ledger.BalanceRecord, bool, error) {
	if amountMicro < 0 {
		return ledger.BalanceRecord{}, false, fmt.Errorf("ledger: amountMicro must be >= 0, got %d", amountMicro)
	}
	return s.mutateRef(ctx, accountID, reference, etag, func(bal int64) (int64, error) {
		return bal + amountMicro, nil
	})
}

// SubtractBalanceRef implements ledger.BalanceStore (reference-idempotent floored-at-zero debit).
func (s *BalanceStore) SubtractBalanceRef(ctx context.Context, accountID string, amountMicro int64, reference, etag string) (ledger.BalanceRecord, bool, error) {
	if amountMicro < 0 {
		return ledger.BalanceRecord{}, false, fmt.Errorf("ledger: amountMicro must be >= 0, got %d", amountMicro)
	}
	return s.mutateRef(ctx, accountID, reference, etag, func(bal int64) (int64, error) {
		newValue := bal - amountMicro
		if newValue < 0 {
			return 0, ledger.ErrBalanceDepleted
		}
		return newValue, nil
	})
}

// mutateRef is the reference-idempotent sibling of mutate. It runs the whole
// read-check-write inside ONE transaction that takes the balance write lock FIRST
// (immediate-mode BEGIN for SQLite, SELECT ... FOR UPDATE for Postgres), so every
// mutation of one account serializes. Under that lock it (1) short-circuits a duplicate
// non-empty reference — one already in applied_references — to a no-op BEFORE the ETag
// check, so a redelivery is idempotent regardless of the caller's ETag; (2) verifies the
// ETag; (3) applies fn (which may floor to ErrBalanceDepleted); (4) UPDATEs the balance
// AND INSERTs the reference in the same transaction. Because the row lock is held from
// the balance read through the commit, two concurrent same-reference mutations can never
// both apply: the second acquires the lock only after the first commits, then sees the
// reference present and no-ops. An empty reference is non-idempotent (records nothing).
func (s *BalanceStore) mutateRef(ctx context.Context, accountID, reference, etag string,
	fn func(bal int64) (newBal int64, err error),
) (ledger.BalanceRecord, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ledger.BalanceRecord{}, false, err
	}
	defer tx.Rollback() //nolint:errcheck

	// Take the balance write lock first so all mutations of this account serialize.
	row := tx.QueryRowContext(ctx,
		s.rebind(`SELECT balance_micro, version FROM balances WHERE account_id = ?`+s.d.LockClause()), accountID)
	var bal, version int64
	if err := row.Scan(&bal, &version); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ledger.BalanceRecord{}, false, ledger.ErrBalanceNotFound
		}
		return ledger.BalanceRecord{}, false, err
	}

	// Idempotency: a duplicate non-empty reference is a no-op, decided under the lock
	// and BEFORE the ETag check.
	if reference != "" {
		var one int
		refErr := tx.QueryRowContext(ctx,
			s.rebind(`SELECT 1 FROM applied_references WHERE account_id = ? AND reference = ?`),
			accountID, reference).Scan(&one)
		switch {
		case refErr == nil:
			if err := tx.Commit(); err != nil {
				return ledger.BalanceRecord{}, false, err
			}
			return ledger.BalanceRecord{AccountID: accountID, BalanceMicro: bal, ETag: etagStr(version)}, false, nil
		case errors.Is(refErr, sql.ErrNoRows):
			// not yet applied — proceed
		default:
			return ledger.BalanceRecord{}, false, refErr
		}
	}

	if etagStr(version) != etag {
		return ledger.BalanceRecord{}, false, ledger.ErrETagMismatch
	}

	newBal, err := fn(bal)
	if err != nil {
		return ledger.BalanceRecord{}, false, err
	}
	newVersion := version + 1
	if _, err := tx.ExecContext(ctx,
		s.rebind(`UPDATE balances SET balance_micro = ?, version = ? WHERE account_id = ?`),
		newBal, newVersion, accountID); err != nil {
		return ledger.BalanceRecord{}, false, err
	}
	if reference != "" {
		if _, err := tx.ExecContext(ctx,
			s.rebind(`INSERT INTO applied_references (account_id, reference) VALUES (?, ?)`),
			accountID, reference); err != nil {
			return ledger.BalanceRecord{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return ledger.BalanceRecord{}, false, err
	}
	return ledger.BalanceRecord{AccountID: accountID, BalanceMicro: newBal, ETag: etagStr(newVersion)}, true, nil
}
