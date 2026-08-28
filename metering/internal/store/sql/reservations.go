package sql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/3dl-dev/freerouter/metering/internal/ledger"
)

// ReservationStore is the durable ledger.ReservationStore. Balance reservations
// survive a process restart, so BalanceLimiter.LoadReservations can recover holds
// left open by a crashed pre-decrement. LoadAndDelete is the atomic claim (the
// dialect's read-delete-in-tx on SQLite, DELETE ... RETURNING on Postgres) that
// prevents a double-settle between concurrent Adjust and Refund.
type ReservationStore struct {
	db *sql.DB
	d  Dialect
}

var _ ledger.ReservationStore = (*ReservationStore)(nil)

func (s *ReservationStore) rebind(q string) string { return rebind(s.d, q) }

const reservationCols = `id, billing_account_id, estimated_cost_micro, created_at, ttl_nanos`

// Save implements ledger.ReservationStore (upsert by ID).
func (s *ReservationStore) Save(ctx context.Context, r ledger.BalanceReservation) error {
	_, err := s.db.ExecContext(ctx, s.rebind(`
		INSERT INTO balance_reservations (id, billing_account_id, estimated_cost_micro, created_at, ttl_nanos)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			billing_account_id   = excluded.billing_account_id,
			estimated_cost_micro = excluded.estimated_cost_micro,
			created_at           = excluded.created_at,
			ttl_nanos            = excluded.ttl_nanos`),
		r.ID, r.BillingAccountID, r.EstimatedCostMicro,
		r.CreatedAt.UTC().Format(rfc3339Nano), int64(r.TTL))
	if err != nil {
		return fmt.Errorf("sqlstore: save reservation: %w", err)
	}
	return nil
}

func scanReservation(sc scanner) (ledger.BalanceReservation, error) {
	var (
		r         ledger.BalanceReservation
		createdAt string
		ttlNanos  int64
	)
	if err := sc.Scan(&r.ID, &r.BillingAccountID, &r.EstimatedCostMicro, &createdAt, &ttlNanos); err != nil {
		return ledger.BalanceReservation{}, err
	}
	t, err := time.Parse(rfc3339Nano, createdAt)
	if err != nil {
		return ledger.BalanceReservation{}, fmt.Errorf("sqlstore: parse created_at: %w", err)
	}
	r.CreatedAt = t
	r.TTL = time.Duration(ttlNanos)
	return r, nil
}

// Load implements ledger.ReservationStore.
func (s *ReservationStore) Load(ctx context.Context, id string) (ledger.BalanceReservation, error) {
	row := s.db.QueryRowContext(ctx, s.rebind(`SELECT `+reservationCols+` FROM balance_reservations WHERE id = ?`), id)
	r, err := scanReservation(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ledger.BalanceReservation{}, ledger.ErrReservationNotFound
	}
	return r, err
}

// Delete implements ledger.ReservationStore (idempotent).
func (s *ReservationStore) Delete(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM balance_reservations WHERE id = ?`), id); err != nil {
		return fmt.Errorf("sqlstore: delete reservation: %w", err)
	}
	return nil
}

// LoadAndDelete implements ledger.ReservationStore — the atomic claim, delegated to
// the dialect's reservation-claim form. A concurrent claimer that lost the race gets
// ErrReservationNotFound, so only one settle/refund wins.
func (s *ReservationStore) LoadAndDelete(ctx context.Context, id string) (ledger.BalanceReservation, error) {
	var r ledger.BalanceReservation
	err := s.d.ClaimReservation(ctx, s.db, reservationCols, id, func(row scanner) error {
		var scanErr error
		r, scanErr = scanReservation(row)
		return scanErr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return ledger.BalanceReservation{}, ledger.ErrReservationNotFound
	}
	if err != nil {
		return ledger.BalanceReservation{}, err
	}
	return r, nil
}

// ListExpired implements ledger.ReservationStore. Reservations with ttl_nanos == 0
// never expire (matching the Memory backend).
func (s *ReservationStore) ListExpired(ctx context.Context, cutoff time.Time) ([]ledger.BalanceReservation, error) {
	all, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	var expired []ledger.BalanceReservation
	for _, r := range all {
		if r.TTL > 0 && r.CreatedAt.Add(r.TTL).Before(cutoff) {
			expired = append(expired, r)
		}
	}
	return expired, nil
}

// List implements ledger.ReservationStore.
func (s *ReservationStore) List(ctx context.Context) ([]ledger.BalanceReservation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+reservationCols+` FROM balance_reservations`)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: list reservations: %w", err)
	}
	defer rows.Close()
	var out []ledger.BalanceReservation
	for rows.Next() {
		r, err := scanReservation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
