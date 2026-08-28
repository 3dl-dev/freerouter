package budget

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"time"

	"github.com/3dl-dev/freerouter/metering/internal/identity"
)

// SpendingLimiter enforces daily and monthly budget caps with a pre-decrement
// model:
//  1. PreDecrement(record, estimatedCost) → reservationID, before the provider call.
//  2. Adjust(reservationID, actualCost) — refunds the overestimate / charges the underestimate.
//  3. Refund(reservationID) — restores the full amount after a provider error.
//
// Fail-closed: a store failure during PreDecrement rejects the request.
type SpendingLimiter struct {
	store      SpendingStore
	maxRetries int
	baseDelay  time.Duration
}

// NewSpendingLimiter creates a SpendingLimiter with production defaults.
func NewSpendingLimiter(store SpendingStore) *SpendingLimiter {
	return &SpendingLimiter{store: store, maxRetries: 3, baseDelay: 10 * time.Millisecond}
}

// PreDecrement atomically decrements the daily+monthly budget by estimatedCost.
// A key with no budget configured (both caps 0) is unlimited: returns ("", nil).
// Returns ("", ErrBudgetExceeded) if either cap would go negative.
func (sl *SpendingLimiter) PreDecrement(ctx context.Context, record identity.KeyRecord, estimatedCost float64) (string, error) {
	if record.DailyBudget == 0 && record.MonthlyBudget == 0 {
		return "", nil // unlimited
	}

	now := time.Now().UTC()
	estimatedMicro := USDToMicro(estimatedCost)

	var dailyRK, monthlyRK, dailyETag, monthlyETag string
	if record.DailyBudget > 0 {
		dailyRK = DailyBudgetKey(now)
		budgetMicro := int64(record.DailyBudget) * 1_000_000
		tag, err := sl.decrementWithRetry(ctx, record.TokenHash, dailyRK, estimatedMicro, budgetMicro)
		if err != nil {
			return "", err
		}
		dailyETag = tag
	}

	if record.MonthlyBudget > 0 {
		monthlyRK = MonthlyBudgetKey(now)
		budgetMicro := int64(record.MonthlyBudget) * 1_000_000
		tag, err := sl.decrementWithRetry(ctx, record.TokenHash, monthlyRK, estimatedMicro, budgetMicro)
		if err != nil {
			if record.DailyBudget > 0 && dailyETag != "" {
				_ = sl.addWithRetry(ctx, record.TokenHash, dailyRK, estimatedMicro)
			}
			return "", err
		}
		monthlyETag = tag
	}

	reservationID, err := generateID()
	if err != nil {
		_ = sl.addWithRetry(ctx, record.TokenHash, dailyRK, estimatedMicro)
		_ = sl.addWithRetry(ctx, record.TokenHash, monthlyRK, estimatedMicro)
		return "", fmt.Errorf("budget: failed to generate reservation ID: %w", err)
	}

	r := Reservation{
		ID:            reservationID,
		KeyHash:       record.TokenHash,
		DailyRK:       dailyRK,
		MonthlyRK:     monthlyRK,
		DailyETag:     dailyETag,
		MonthlyETag:   monthlyETag,
		EstimatedCost: estimatedCost,
		CreatedAt:     now,
	}
	if err := sl.store.SaveReservation(ctx, r); err != nil {
		_ = sl.addWithRetry(ctx, record.TokenHash, dailyRK, estimatedMicro)
		_ = sl.addWithRetry(ctx, record.TokenHash, monthlyRK, estimatedMicro)
		return "", fmt.Errorf("budget: failed to save reservation: %w", err)
	}
	return reservationID, nil
}

// Adjust settles a reservation with the actual cost (refund overestimate / charge
// underestimate). An empty reservationID (unlimited key) is a no-op.
func (sl *SpendingLimiter) Adjust(ctx context.Context, reservationID string, actualCost float64) error {
	if actualCost < 0 {
		return fmt.Errorf("budget: adjust: actualCost must be >= 0, got %v", actualCost)
	}
	if reservationID == "" {
		return nil
	}

	r, err := sl.store.GetReservation(ctx, reservationID)
	if err != nil {
		return fmt.Errorf("budget: adjust: %w", err)
	}
	if r.KeyHash == "" {
		_ = sl.store.DeleteReservation(ctx, reservationID)
		return fmt.Errorf("budget: adjust: reservation %s has empty KeyHash", reservationID)
	}

	diffMicro := USDToMicro(r.EstimatedCost) - USDToMicro(actualCost) // + = refund, - = charge more
	if diffMicro > 0 {
		if r.DailyRK != "" {
			_ = sl.addWithRetry(ctx, r.KeyHash, r.DailyRK, diffMicro)
		}
		if r.MonthlyRK != "" {
			_ = sl.addWithRetry(ctx, r.KeyHash, r.MonthlyRK, diffMicro)
		}
	} else if diffMicro < 0 {
		charge := -diffMicro
		if r.DailyRK != "" {
			_ = sl.decrementExistingWithRetry(ctx, r.KeyHash, r.DailyRK, charge)
		}
		if r.MonthlyRK != "" {
			_ = sl.decrementExistingWithRetry(ctx, r.KeyHash, r.MonthlyRK, charge)
		}
	}

	_ = sl.store.DeleteReservation(ctx, reservationID)
	return nil
}

// Refund fully restores the pre-decremented amount for a failed request.
func (sl *SpendingLimiter) Refund(ctx context.Context, reservationID string) error {
	if reservationID == "" {
		return nil
	}
	r, err := sl.store.GetReservation(ctx, reservationID)
	if err != nil {
		return fmt.Errorf("budget: refund: %w", err)
	}
	if r.KeyHash == "" {
		_ = sl.store.DeleteReservation(ctx, reservationID)
		return fmt.Errorf("budget: refund: reservation %s has empty KeyHash", reservationID)
	}
	estimatedMicro := USDToMicro(r.EstimatedCost)
	if r.DailyRK != "" {
		_ = sl.addWithRetry(ctx, r.KeyHash, r.DailyRK, estimatedMicro)
	}
	if r.MonthlyRK != "" {
		_ = sl.addWithRetry(ctx, r.KeyHash, r.MonthlyRK, estimatedMicro)
	}
	_ = sl.store.DeleteReservation(ctx, reservationID)
	return nil
}

// decrementWithRetry decrements a counter under ETag CAS, initializing it from the
// configured budget on first use. Returns ErrBudgetExceeded when insufficient.
func (sl *SpendingLimiter) decrementWithRetry(ctx context.Context, pk, rk string, amountMicro, budgetMicro int64) (string, error) {
	for attempt := 0; attempt <= sl.maxRetries; attempt++ {
		if attempt > 0 {
			if err := sl.backoff(ctx, attempt); err != nil {
				return "", err
			}
		}

		_, etag, err := sl.store.GetBudget(ctx, pk, rk)
		if err != nil {
			return "", fmt.Errorf("budget: store unavailable: %w", err)
		}

		if etag == "" {
			_, initETag, addErr := sl.store.AddBudget(ctx, pk, rk, budgetMicro, "")
			if addErr != nil {
				if errors.Is(addErr, ErrConflict) {
					continue
				}
				return "", fmt.Errorf("budget: failed to initialize counter: %w", addErr)
			}
			_, newETag, decErr := sl.store.DecrementBudget(ctx, pk, rk, amountMicro, initETag)
			if decErr != nil {
				if errors.Is(decErr, ErrConflict) {
					continue
				}
				if errors.Is(decErr, ErrBudgetExceeded) {
					return "", ErrBudgetExceeded
				}
				return "", decErr
			}
			return newETag, nil
		}

		_, newETag, decErr := sl.store.DecrementBudget(ctx, pk, rk, amountMicro, etag)
		if decErr != nil {
			if errors.Is(decErr, ErrBudgetExceeded) {
				return "", ErrBudgetExceeded
			}
			if errors.Is(decErr, ErrConflict) {
				continue
			}
			return "", fmt.Errorf("budget: decrement failed: %w", decErr)
		}
		return newETag, nil
	}
	return "", fmt.Errorf("budget: decrement failed after %d retries", sl.maxRetries)
}

// decrementExistingWithRetry decrements an existing counter (Adjust underestimate).
// Best-effort: the request already completed, so a depleted budget fails open.
func (sl *SpendingLimiter) decrementExistingWithRetry(ctx context.Context, pk, rk string, amountMicro int64) error {
	if pk == "" || rk == "" {
		return fmt.Errorf("budget: decrementExisting: empty key (pk=%q, rk=%q)", pk, rk)
	}
	for attempt := 0; attempt <= sl.maxRetries; attempt++ {
		if attempt > 0 {
			if err := sl.backoff(ctx, attempt); err != nil {
				return err
			}
		}
		_, etag, err := sl.store.GetBudget(ctx, pk, rk)
		if err != nil {
			return fmt.Errorf("budget: store unavailable: %w", err)
		}
		if etag == "" {
			return nil // nothing to decrement
		}
		_, _, decErr := sl.store.DecrementBudget(ctx, pk, rk, amountMicro, etag)
		if decErr == nil {
			return nil
		}
		if errors.Is(decErr, ErrConflict) {
			continue
		}
		if errors.Is(decErr, ErrBudgetExceeded) {
			return nil // request already completed — accept fail-open
		}
		return fmt.Errorf("budget: decrement failed: %w", decErr)
	}
	return fmt.Errorf("budget: decrement failed after %d retries", sl.maxRetries)
}

// addWithRetry adds amountMicro back to a counter (best-effort refund).
func (sl *SpendingLimiter) addWithRetry(ctx context.Context, pk, rk string, amountMicro int64) error {
	if pk == "" || rk == "" {
		return fmt.Errorf("budget: add: empty key (pk=%q, rk=%q)", pk, rk)
	}
	for attempt := 0; attempt <= sl.maxRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(sl.baseDelay * (1 << uint(attempt-1))):
			}
		}
		_, etag, err := sl.store.GetBudget(ctx, pk, rk)
		if err != nil {
			continue
		}
		_, _, err = sl.store.AddBudget(ctx, pk, rk, amountMicro, etag)
		if err == nil {
			return nil
		}
		if errors.Is(err, ErrConflict) {
			continue
		}
		return err
	}
	return fmt.Errorf("budget: refund failed after %d retries", sl.maxRetries)
}

func (sl *SpendingLimiter) backoff(ctx context.Context, attempt int) error {
	delay := sl.baseDelay * (1 << uint(attempt-1))
	var jitter time.Duration
	if delay > 0 {
		jitter = time.Duration(mathrand.Int64N(int64(delay)))
	}
	select {
	case <-ctx.Done():
		return fmt.Errorf("budget: context cancelled: %w", ctx.Err())
	case <-time.After(delay + jitter):
		return nil
	}
}

func generateID() (string, error) {
	b := make([]byte, 16)
	if _, err := cryptorand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
