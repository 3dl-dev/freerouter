// Package budget enforces per-key daily/monthly spend caps with a pre-decrement
// model (forge's ratelimit package, slimmed to spending per the metering-library
// design §2 — RPM/TPM dropped). µUSD arithmetic keeps money exact.
//
// Extraction invariant: this package imports only the standard library and the
// library-internal identity package.
package budget

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrBudgetExceeded is returned when a pre-decrement would exceed the daily or
// monthly budget (HTTP 402).
var ErrBudgetExceeded = errors.New("budget: budget exceeded")

// ErrConflict is returned by the store on an ETag mismatch (concurrent update).
var ErrConflict = errors.New("budget: counter conflict (etag mismatch)")

// ErrReservationNotFound is returned by the store when a reservation ID is unknown.
var ErrReservationNotFound = errors.New("budget: reservation not found")

// SpendingStore is the storage backend for budget counters + reservations.
// Counters are stored as int64 µUSD (1e6 µUSD = 1 USD) for exact arithmetic.
type SpendingStore interface {
	// DecrementBudget atomically subtracts amountMicro from the counter at (pk, rk)
	// if the result would not go below zero. Returns ErrBudgetExceeded if it would,
	// ErrConflict on an ETag mismatch.
	DecrementBudget(ctx context.Context, pk, rk string, amountMicro int64, etag string) (newValue int64, newETag string, err error)
	// GetBudget reads the current counter and ETag. Returns (0, "", nil) if absent.
	GetBudget(ctx context.Context, pk, rk string) (value int64, etag string, err error)
	// AddBudget adds amountMicro to the counter (refunds/adjustments), creating it
	// if absent.
	AddBudget(ctx context.Context, pk, rk string, amountMicro int64, etag string) (newValue int64, newETag string, err error)
	// SaveReservation persists a spending reservation.
	SaveReservation(ctx context.Context, r Reservation) error
	// GetReservation retrieves a reservation by ID.
	GetReservation(ctx context.Context, id string) (Reservation, error)
	// DeleteReservation removes a settled reservation.
	DeleteReservation(ctx context.Context, id string) error
}

// Reservation tracks a pre-decremented spending commitment.
type Reservation struct {
	ID            string
	KeyHash       string
	DailyRK       string
	MonthlyRK     string
	DailyETag     string
	MonthlyETag   string
	EstimatedCost float64 // USD
	CreatedAt     time.Time
}

// DailyBudgetKey returns the row key for the daily budget counter.
func DailyBudgetKey(t time.Time) string {
	return fmt.Sprintf("daily:%s", t.UTC().Format("2006-01-02"))
}

// MonthlyBudgetKey returns the row key for the monthly budget counter.
func MonthlyBudgetKey(t time.Time) string {
	return fmt.Sprintf("monthly:%s", t.UTC().Format("2006-01"))
}

// maxSafeUSD caps USDToMicro conservatively to avoid int64 overflow.
const maxSafeUSD = 1e12

// USDToMicro converts a USD float to µUSD. Panics above maxSafeUSD (caller bug).
// Negative values convert to 0.
func USDToMicro(usd float64) int64 {
	if usd > maxSafeUSD {
		panic(fmt.Sprintf("budget: USDToMicro: value %v exceeds maxSafeUSD %v (would overflow int64)", usd, maxSafeUSD))
	}
	if usd < 0 {
		return 0
	}
	return int64(usd * 1_000_000)
}

// MicroToUSD converts µUSD back to a USD float.
func MicroToUSD(micro int64) float64 {
	return float64(micro) / 1_000_000
}
