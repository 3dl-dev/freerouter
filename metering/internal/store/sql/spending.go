package sql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/3dl-dev/freerouter/metering/internal/budget"
)

// SpendingStore is the durable budget.SpendingStore: per-key daily/monthly budget
// counters (int64 µUSD with a version-ETag) plus spending reservations. Counters
// persist across restarts, so a key's spend-to-date within its window is not reset by
// a scale-to-zero cold start. Each counter mutation is a single-transaction CAS
// mirroring MemorySpendingStore's generation-ETag scheme.
type SpendingStore struct {
	db *sql.DB
	d  Dialect
}

var _ budget.SpendingStore = (*SpendingStore)(nil)

func (s *SpendingStore) rebind(q string) string { return rebind(s.d, q) }

// GetBudget implements budget.SpendingStore. Returns (0, "", nil) when the counter
// does not exist (treated as unlimited / not configured).
func (s *SpendingStore) GetBudget(ctx context.Context, pk, rk string) (int64, string, error) {
	var value, version int64
	row := s.db.QueryRowContext(ctx, s.rebind(`SELECT value_micro, version FROM spending_budgets WHERE pk = ? AND rk = ?`), pk, rk)
	if err := row.Scan(&value, &version); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, "", nil
		}
		return 0, "", fmt.Errorf("sqlstore: get budget: %w", err)
	}
	return value, etagStr(version), nil
}

// DecrementBudget implements budget.SpendingStore. ErrConflict when the counter is
// absent or the etag is stale; ErrBudgetExceeded when value-amount < 0.
func (s *SpendingStore) DecrementBudget(ctx context.Context, pk, rk string, amountMicro int64, etag string) (int64, string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, "", err
	}
	defer tx.Rollback() //nolint:errcheck

	var value, version int64
	row := tx.QueryRowContext(ctx, s.rebind(`SELECT value_micro, version FROM spending_budgets WHERE pk = ? AND rk = ?`+s.d.LockClause()), pk, rk)
	err = row.Scan(&value, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", budget.ErrConflict // never create on the decrement path (mirrors Memory)
	}
	if err != nil {
		return 0, "", err
	}
	if etagStr(version) != etag {
		return 0, "", budget.ErrConflict
	}
	newValue := value - amountMicro
	if newValue < 0 {
		return 0, "", budget.ErrBudgetExceeded
	}
	newVersion := version + 1
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE spending_budgets SET value_micro = ?, version = ? WHERE pk = ? AND rk = ?`),
		newValue, newVersion, pk, rk); err != nil {
		return 0, "", err
	}
	if err := tx.Commit(); err != nil {
		return 0, "", err
	}
	return newValue, etagStr(newVersion), nil
}

// AddBudget implements budget.SpendingStore. Creates the counter (value=amount) if
// absent; otherwise etag-checked add. Refund/adjust path.
func (s *SpendingStore) AddBudget(ctx context.Context, pk, rk string, amountMicro int64, etag string) (int64, string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, "", err
	}
	defer tx.Rollback() //nolint:errcheck

	var value, version int64
	row := tx.QueryRowContext(ctx, s.rebind(`SELECT value_micro, version FROM spending_budgets WHERE pk = ? AND rk = ?`+s.d.LockClause()), pk, rk)
	err = row.Scan(&value, &version)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO spending_budgets (pk, rk, value_micro, version) VALUES (?, ?, ?, 1)`),
			pk, rk, amountMicro); err != nil {
			return 0, "", err
		}
		if err := tx.Commit(); err != nil {
			return 0, "", err
		}
		return amountMicro, etagStr(1), nil
	}
	if err != nil {
		return 0, "", err
	}
	if etag != "" && etagStr(version) != etag {
		return 0, "", budget.ErrConflict
	}
	newValue := value + amountMicro
	newVersion := version + 1
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE spending_budgets SET value_micro = ?, version = ? WHERE pk = ? AND rk = ?`),
		newValue, newVersion, pk, rk); err != nil {
		return 0, "", err
	}
	if err := tx.Commit(); err != nil {
		return 0, "", err
	}
	return newValue, etagStr(newVersion), nil
}

// SaveReservation implements budget.SpendingStore (upsert by ID).
func (s *SpendingStore) SaveReservation(ctx context.Context, r budget.Reservation) error {
	_, err := s.db.ExecContext(ctx, s.rebind(`
		INSERT INTO spending_reservations (id, key_hash, daily_rk, monthly_rk, daily_etag, monthly_etag, estimated_cost, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			key_hash = excluded.key_hash, daily_rk = excluded.daily_rk, monthly_rk = excluded.monthly_rk,
			daily_etag = excluded.daily_etag, monthly_etag = excluded.monthly_etag,
			estimated_cost = excluded.estimated_cost, created_at = excluded.created_at`),
		r.ID, r.KeyHash, r.DailyRK, r.MonthlyRK, r.DailyETag, r.MonthlyETag,
		r.EstimatedCost, r.CreatedAt.UTC().Format(rfc3339Nano))
	if err != nil {
		return fmt.Errorf("sqlstore: save spending reservation: %w", err)
	}
	return nil
}

// GetReservation implements budget.SpendingStore.
func (s *SpendingStore) GetReservation(ctx context.Context, id string) (budget.Reservation, error) {
	var (
		r         budget.Reservation
		createdAt string
	)
	row := s.db.QueryRowContext(ctx,
		s.rebind(`SELECT id, key_hash, daily_rk, monthly_rk, daily_etag, monthly_etag, estimated_cost, created_at FROM spending_reservations WHERE id = ?`), id)
	if err := row.Scan(&r.ID, &r.KeyHash, &r.DailyRK, &r.MonthlyRK, &r.DailyETag, &r.MonthlyETag, &r.EstimatedCost, &createdAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return budget.Reservation{}, budget.ErrReservationNotFound
		}
		return budget.Reservation{}, err
	}
	t, err := time.Parse(rfc3339Nano, createdAt)
	if err != nil {
		return budget.Reservation{}, fmt.Errorf("sqlstore: parse created_at: %w", err)
	}
	r.CreatedAt = t
	return r, nil
}

// DeleteReservation implements budget.SpendingStore.
func (s *SpendingStore) DeleteReservation(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM spending_reservations WHERE id = ?`), id)
	if err != nil {
		return fmt.Errorf("sqlstore: delete spending reservation: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return budget.ErrReservationNotFound
	}
	return nil
}
