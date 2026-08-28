package table

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/data/aztables"

	"github.com/3dl-dev/freerouter/metering/internal/budget"
)

// SpendingStore is the durable budget.SpendingStore over Table Storage: per-key
// daily/monthly budget counters (int64 µUSD, with the server ETag as the
// optimistic-concurrency token) in one table, plus spending reservations in another.
// Counters persist across restarts, so a key's spend-to-date within its window is not
// reset by a scale-to-zero cold start. Each counter mutation is a read + conditional
// UpdateEntity CAS mirroring MemorySpendingStore's generation-ETag scheme, with a 412
// mapped to ErrConflict so the SpendingLimiter's bounded retry converges.
//
// Budget counter key: PartitionKey = pk (the key hash), RowKey = rk (the daily/monthly
// window key). Reservation key: RowKey = reservation id under one partition.
type SpendingStore struct {
	budgets      *aztables.Client
	reservations *aztables.Client
}

var _ budget.SpendingStore = (*SpendingStore)(nil)

type budgetEntity struct {
	PartitionKey string `json:"PartitionKey"` // pk
	RowKey       string `json:"RowKey"`       // rk
	ValueMicro   string `json:"ValueMicro"`   // decimal int64 µUSD
}

// readBudget fetches the counter value + server ETag. A 404 is (0, "", not-found=true).
func (s *SpendingStore) readBudget(ctx context.Context, pk, rk string) (int64, string, bool, error) {
	resp, err := s.budgets.GetEntity(ctx, pk, rk, nil)
	if err != nil {
		if isNotFound(err) {
			return 0, "", false, nil
		}
		return 0, "", false, fmt.Errorf("tablestore: get budget: %w", err)
	}
	var e budgetEntity
	if err := unmarshalEntity(resp.Value, &e); err != nil {
		return 0, "", false, err
	}
	v, err := atoi(e.ValueMicro)
	if err != nil {
		return 0, "", false, fmt.Errorf("tablestore: parse value_micro: %w", err)
	}
	return v, string(resp.ETag), true, nil
}

func (s *SpendingStore) writeBudget(ctx context.Context, pk, rk string, value int64, ifMatch string) (string, error) {
	e := budgetEntity{PartitionKey: pk, RowKey: rk, ValueMicro: itoa(value)}
	data, err := marshalEntity(e)
	if err != nil {
		return "", err
	}
	resp, err := s.budgets.UpdateEntity(ctx, data, &aztables.UpdateEntityOptions{
		IfMatch:    etagPtr(ifMatch),
		UpdateMode: aztables.UpdateModeReplace,
	})
	if err != nil {
		return "", err
	}
	return string(resp.ETag), nil
}

// GetBudget implements budget.SpendingStore. Returns (0, "", nil) when absent (unlimited
// / not configured) — matching Memory/SQL.
func (s *SpendingStore) GetBudget(ctx context.Context, pk, rk string) (int64, string, error) {
	v, etag, ok, err := s.readBudget(ctx, pk, rk)
	if err != nil {
		return 0, "", err
	}
	if !ok {
		return 0, "", nil
	}
	return v, etag, nil
}

// DecrementBudget implements budget.SpendingStore. ErrConflict when the counter is
// absent or the etag is stale (or a concurrent write wins the 412); ErrBudgetExceeded
// when value-amount < 0. Never creates on the decrement path (mirrors Memory).
func (s *SpendingStore) DecrementBudget(ctx context.Context, pk, rk string, amountMicro int64, etag string) (int64, string, error) {
	value, curETag, ok, err := s.readBudget(ctx, pk, rk)
	if err != nil {
		return 0, "", err
	}
	if !ok || etag == "" || curETag != etag {
		return 0, "", budget.ErrConflict
	}
	newValue := value - amountMicro
	if newValue < 0 {
		return 0, "", budget.ErrBudgetExceeded
	}
	newETag, err := s.writeBudget(ctx, pk, rk, newValue, curETag)
	if err != nil {
		if isPreconditionFailed(err) || isNotFound(err) {
			return 0, "", budget.ErrConflict
		}
		return 0, "", fmt.Errorf("tablestore: decrement budget: %w", err)
	}
	return newValue, newETag, nil
}

// AddBudget implements budget.SpendingStore. Creates the counter (value=amount) if
// absent; otherwise an etag-checked add (refund/adjust path). A create race (409) or a
// stale update (412) maps to ErrConflict so the caller retries.
func (s *SpendingStore) AddBudget(ctx context.Context, pk, rk string, amountMicro int64, etag string) (int64, string, error) {
	value, curETag, ok, err := s.readBudget(ctx, pk, rk)
	if err != nil {
		return 0, "", err
	}
	if !ok {
		e := budgetEntity{PartitionKey: pk, RowKey: rk, ValueMicro: itoa(amountMicro)}
		data, merr := marshalEntity(e)
		if merr != nil {
			return 0, "", merr
		}
		resp, aerr := s.budgets.AddEntity(ctx, data, nil)
		if aerr != nil {
			if isConflict(aerr) {
				return 0, "", budget.ErrConflict // raced create — caller re-reads and retries
			}
			return 0, "", fmt.Errorf("tablestore: add budget (create): %w", aerr)
		}
		return amountMicro, string(resp.ETag), nil
	}
	if etag != "" && curETag != etag {
		return 0, "", budget.ErrConflict
	}
	newValue := value + amountMicro
	newETag, err := s.writeBudget(ctx, pk, rk, newValue, curETag)
	if err != nil {
		if isPreconditionFailed(err) || isNotFound(err) {
			return 0, "", budget.ErrConflict
		}
		return 0, "", fmt.Errorf("tablestore: add budget: %w", err)
	}
	return newValue, newETag, nil
}

// --- spending reservations ---

type spendReservationEntity struct {
	PartitionKey string `json:"PartitionKey"` // partSpendRes
	RowKey       string `json:"RowKey"`       // reservation id

	KeyHash       string `json:"KeyHash"`
	DailyRK       string `json:"DailyRK"`
	MonthlyRK     string `json:"MonthlyRK"`
	DailyETag     string `json:"DailyETag"`
	MonthlyETag   string `json:"MonthlyETag"`
	EstimatedCost string `json:"EstimatedCost"` // USD float, string-encoded
	CreatedAt     string `json:"CreatedAt"`
}

// SaveReservation implements budget.SpendingStore (upsert by id).
func (s *SpendingStore) SaveReservation(ctx context.Context, r budget.Reservation) error {
	e := spendReservationEntity{
		PartitionKey:  partSpendRes,
		RowKey:        r.ID,
		KeyHash:       r.KeyHash,
		DailyRK:       r.DailyRK,
		MonthlyRK:     r.MonthlyRK,
		DailyETag:     r.DailyETag,
		MonthlyETag:   r.MonthlyETag,
		EstimatedCost: strconv.FormatFloat(r.EstimatedCost, 'g', -1, 64),
		CreatedAt:     r.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
	data, err := marshalEntity(e)
	if err != nil {
		return err
	}
	if _, err := s.reservations.UpsertEntity(ctx, data, &aztables.UpsertEntityOptions{
		UpdateMode: aztables.UpdateModeReplace,
	}); err != nil {
		return fmt.Errorf("tablestore: save spending reservation: %w", err)
	}
	return nil
}

// GetReservation implements budget.SpendingStore.
func (s *SpendingStore) GetReservation(ctx context.Context, id string) (budget.Reservation, error) {
	resp, err := s.reservations.GetEntity(ctx, partSpendRes, id, nil)
	if err != nil {
		if isNotFound(err) {
			return budget.Reservation{}, budget.ErrReservationNotFound
		}
		return budget.Reservation{}, fmt.Errorf("tablestore: get spending reservation: %w", err)
	}
	var e spendReservationEntity
	if err := unmarshalEntity(resp.Value, &e); err != nil {
		return budget.Reservation{}, err
	}
	cost, err := strconv.ParseFloat(e.EstimatedCost, 64)
	if err != nil {
		return budget.Reservation{}, fmt.Errorf("tablestore: parse estimated_cost: %w", err)
	}
	r := budget.Reservation{
		ID:            e.RowKey,
		KeyHash:       e.KeyHash,
		DailyRK:       e.DailyRK,
		MonthlyRK:     e.MonthlyRK,
		DailyETag:     e.DailyETag,
		MonthlyETag:   e.MonthlyETag,
		EstimatedCost: cost,
	}
	if t, err := time.Parse(time.RFC3339Nano, e.CreatedAt); err == nil {
		r.CreatedAt = t
	}
	return r, nil
}

// DeleteReservation implements budget.SpendingStore. A 404 maps to ErrReservationNotFound
// (mirrors the SQL "rows affected == 0").
func (s *SpendingStore) DeleteReservation(ctx context.Context, id string) error {
	if _, err := s.reservations.DeleteEntity(ctx, partSpendRes, id, nil); err != nil {
		if isNotFound(err) {
			return budget.ErrReservationNotFound
		}
		return fmt.Errorf("tablestore: delete spending reservation: %w", err)
	}
	return nil
}
