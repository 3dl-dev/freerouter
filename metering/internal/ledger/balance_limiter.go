package ledger

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	mathrand "math/rand/v2"
	"time"

	"github.com/3dl-dev/freerouter/metering/internal/tenant"
)

// BalanceLimiter enforces account-level cash balance limits with a pre-decrement
// model over the SINGLE-POOL path:
//  1. PreDecrement(accountID, estimatedCostMicro) → reservationID — resolves the
//     billing terminus up the tree and atomically decrements its balance, respecting
//     the spending floor. Below the floor → ErrBalanceDepleted (402).
//  2. Adjust(reservationID, actualCostMicro) — refunds the overestimate / charges the
//     underestimate.
//  3. Refund(reservationID) — restores the full pre-decremented amount.
//
// Fail-closed: a store failure during PreDecrement rejects the request. Concurrency
// is handled by ETag CAS with bounded retries. Adjust/Refund atomically claim the
// reservation via LoadAndDelete, so concurrent settle/reconcile cannot double-spend.
type BalanceLimiter struct {
	balances       BalanceStore
	accounts       tenant.AccountStore
	reservations   ReservationStore
	maxRetries     int
	baseDelay      time.Duration
	reservationTTL time.Duration
}

// NewBalanceLimiterWithStore creates a BalanceLimiter using the provided
// ReservationStore (pass a durable store for crash recovery).
func NewBalanceLimiterWithStore(balances BalanceStore, accounts tenant.AccountStore, store ReservationStore) *BalanceLimiter {
	return &BalanceLimiter{
		balances:       balances,
		accounts:       accounts,
		reservations:   store,
		maxRetries:     3,
		baseDelay:      10 * time.Millisecond,
		reservationTTL: DefaultReservationTTL,
	}
}

// NewBalanceLimiterMemory creates a BalanceLimiter with an in-memory reservation store.
func NewBalanceLimiterMemory(balances BalanceStore, accounts tenant.AccountStore) *BalanceLimiter {
	return NewBalanceLimiterWithStore(balances, accounts, NewMemoryReservationStore())
}

// NewBalanceLimiterWithTTL creates a BalanceLimiter with a custom reservation TTL
// (for tests that need a short TTL without wall-clock sleeps).
func NewBalanceLimiterWithTTL(balances BalanceStore, accounts tenant.AccountStore, ttl time.Duration) *BalanceLimiter {
	bl := NewBalanceLimiterMemory(balances, accounts)
	bl.reservationTTL = ttl
	return bl
}

// LoadReservations recovers reservations from the store after a restart, refunding
// any past their TTL. Refund uses LoadAndDelete, so a concurrent reconciler sweep on
// the same ID gets ErrReservationNotFound and skips it (no double-refund). Call once
// on startup before serving requests.
func (bl *BalanceLimiter) LoadReservations(ctx context.Context) error {
	all, err := bl.reservations.List(ctx)
	if err != nil {
		return fmt.Errorf("ledger: load reservations: %w", err)
	}
	now := time.Now().UTC()
	for _, r := range all {
		if r.TTL > 0 && r.CreatedAt.Add(r.TTL).Before(now) {
			if err := bl.Refund(ctx, r.ID); err != nil && !errors.Is(err, ErrReservationNotFound) {
				slog.WarnContext(ctx, "ledger: load_reservations: refund failed — balance may be under-restored",
					"reservation_id", r.ID, "estimated_cost_micro", r.EstimatedCostMicro, "error", err)
			}
		}
	}
	return nil
}

// PreDecrement atomically decrements the billing terminus balance by
// estimatedCostMicro. Returns (reservationID, nil) on success, ("", nil) when the
// terminus uses the "none" provider (balance enforcement bypassed),
// ("", ErrBalanceDepleted) below the floor, or ("", err) on store failure (fail-closed).
func (bl *BalanceLimiter) PreDecrement(ctx context.Context, accountID string, estimatedCostMicro int64) (string, error) {
	terminus, err := bl.accounts.ResolveBillingAccount(ctx, accountID)
	if err != nil {
		if errors.Is(err, tenant.ErrAccountNotFound) {
			return "", fmt.Errorf("ledger: account %q has no billing record: %w", accountID, tenant.ErrNoBillingTerminus)
		}
		return "", fmt.Errorf("ledger: resolve billing account: %w", err)
	}

	// Resolve the spending floor: requesting account's floor if set, else the terminus's.
	var floor int64
	if accountID == terminus.AccountID {
		floor = terminus.ResolvedFloorMicro()
	} else {
		requester, getErr := bl.accounts.Get(ctx, accountID)
		if getErr != nil {
			return "", fmt.Errorf("ledger: get requesting account: %w", getErr)
		}
		if requester.SpendingFloor != nil {
			floor = *requester.SpendingFloor
		} else {
			floor = terminus.ResolvedFloorMicro()
		}
	}

	// "none" provider bypasses balance enforcement entirely (internal/complimentary).
	if terminus.BillingProvider != nil && *terminus.BillingProvider == "none" {
		return "", nil
	}

	billingAccountID := terminus.AccountID

	// Ensure a balance record exists before decrementing (fail-closed otherwise).
	if _, err := bl.balances.GetBalance(ctx, billingAccountID); err != nil {
		if errors.Is(err, ErrBalanceNotFound) {
			return "", fmt.Errorf("ledger: no balance record for account %q: %w", billingAccountID, ErrBalanceNotFound)
		}
		return "", fmt.Errorf("ledger: balance store unavailable: %w", err)
	}

	if err := bl.decrementWithRetry(ctx, billingAccountID, estimatedCostMicro, floor); err != nil {
		return "", err
	}

	reservationID, err := generateBalanceID()
	if err != nil {
		_ = bl.addWithRetry(ctx, billingAccountID, estimatedCostMicro)
		return "", fmt.Errorf("ledger: failed to generate reservation ID: %w", err)
	}

	reservation := BalanceReservation{
		ID:                 reservationID,
		BillingAccountID:   billingAccountID,
		EstimatedCostMicro: estimatedCostMicro,
		CreatedAt:          time.Now().UTC(),
		TTL:                bl.reservationTTL,
	}
	if err := bl.reservations.Save(ctx, reservation); err != nil {
		_ = bl.addWithRetry(ctx, billingAccountID, estimatedCostMicro)
		return "", fmt.Errorf("ledger: failed to save reservation: %w", err)
	}
	return reservationID, nil
}

// Adjust settles a reservation with the actual cost. An empty reservationID (no
// balance configured / "none" provider) is a no-op. The reservation is atomically
// claimed before any balance op — a concurrent Adjust/Refund gets ErrReservationNotFound.
func (bl *BalanceLimiter) Adjust(ctx context.Context, reservationID string, actualCostMicro int64) error {
	if reservationID == "" {
		return nil
	}
	r, err := bl.reservations.LoadAndDelete(ctx, reservationID)
	if err != nil {
		if errors.Is(err, ErrReservationNotFound) {
			return fmt.Errorf("ledger: adjust: reservation %q not found (already settled?): %w", reservationID, ErrReservationNotFound)
		}
		return fmt.Errorf("ledger: adjust: load reservation: %w", err)
	}

	diffMicro := r.EstimatedCostMicro - actualCostMicro // + = overestimate (refund), - = underestimate (charge)
	if diffMicro > 0 {
		// Reservation already claimed — a failed refund is a silent overcharge; log it.
		if err := bl.addWithRetry(ctx, r.BillingAccountID, diffMicro); err != nil {
			slog.WarnContext(ctx, "ledger: adjust: overestimate refund failed — customer overcharged",
				"reservation_id", reservationID, "account", r.BillingAccountID, "refund_micro", diffMicro, "error", err)
		}
	} else if diffMicro < 0 {
		charge := -diffMicro
		if err := bl.decrementBestEffort(ctx, r.BillingAccountID, charge); err != nil {
			return fmt.Errorf("ledger: adjust: underestimate charge failed (reservation %s, account %s, diff %d µUSD): %w",
				reservationID, r.BillingAccountID, charge, err)
		}
	}
	return nil
}

// Refund fully restores the pre-decremented amount. An empty reservationID is a
// no-op. The reservation is atomically claimed first (double-refund guard).
func (bl *BalanceLimiter) Refund(ctx context.Context, reservationID string) error {
	if reservationID == "" {
		return nil
	}
	r, err := bl.reservations.LoadAndDelete(ctx, reservationID)
	if err != nil {
		if errors.Is(err, ErrReservationNotFound) {
			return fmt.Errorf("ledger: refund: reservation %q not found (already settled?): %w", reservationID, ErrReservationNotFound)
		}
		return fmt.Errorf("ledger: refund: load reservation: %w", err)
	}
	if err := bl.addWithRetry(ctx, r.BillingAccountID, r.EstimatedCostMicro); err != nil {
		slog.WarnContext(ctx, "ledger: refund: balance refund failed — customer balance under-restored",
			"reservation_id", reservationID, "account", r.BillingAccountID, "amount_micro", r.EstimatedCostMicro, "error", err)
	}
	return nil
}

// BillingAccountID returns the billing terminus recorded in the reservation, or ""
// if not found (expired / never created).
func (bl *BalanceLimiter) BillingAccountID(reservationID string) string {
	if reservationID == "" {
		return ""
	}
	r, err := bl.reservations.Load(context.Background(), reservationID)
	if err != nil {
		return ""
	}
	return r.BillingAccountID
}

// ExpiredReservations returns the IDs of reservations past their TTL (leaked holds).
func (bl *BalanceLimiter) ExpiredReservations() []string {
	expired, err := bl.reservations.ListExpired(context.Background(), time.Now().UTC())
	if err != nil {
		return nil
	}
	ids := make([]string, 0, len(expired))
	for _, r := range expired {
		ids = append(ids, r.ID)
	}
	return ids
}

// decrementWithRetry performs an ETag-based decrement with retries.
func (bl *BalanceLimiter) decrementWithRetry(ctx context.Context, accountID string, amountMicro, floor int64) error {
	for attempt := 0; attempt <= bl.maxRetries; attempt++ {
		if attempt > 0 {
			if err := bl.backoff(ctx, attempt); err != nil {
				return err
			}
		}
		rec, err := bl.balances.GetBalance(ctx, accountID)
		if err != nil {
			if errors.Is(err, ErrBalanceNotFound) {
				return fmt.Errorf("ledger: no balance record for account %q: %w", accountID, ErrBalanceNotFound)
			}
			return fmt.Errorf("ledger: balance store unavailable: %w", err)
		}
		_, decErr := bl.balances.DecrementBalance(ctx, accountID, amountMicro, floor, rec.ETag)
		if decErr == nil {
			return nil
		}
		if errors.Is(decErr, ErrBalanceDepleted) {
			return ErrBalanceDepleted
		}
		if errors.Is(decErr, ErrETagMismatch) {
			continue
		}
		return fmt.Errorf("ledger: decrement failed: %w", decErr)
	}
	return fmt.Errorf("ledger: decrement failed after %d retries", bl.maxRetries)
}

// decrementBestEffort charges an underestimate difference (request already completed).
// Uses math.MinInt64 as the floor so it always succeeds regardless of balance.
func (bl *BalanceLimiter) decrementBestEffort(ctx context.Context, accountID string, amountMicro int64) error {
	var lastErr error
	for attempt := 0; attempt <= bl.maxRetries; attempt++ {
		if attempt > 0 {
			if err := bl.backoff(ctx, attempt); err != nil {
				return err
			}
		}
		rec, err := bl.balances.GetBalance(ctx, accountID)
		if err != nil {
			lastErr = fmt.Errorf("ledger: decrement best-effort: get balance: %w", err)
			continue
		}
		_, decErr := bl.balances.DecrementBalance(ctx, accountID, amountMicro, math.MinInt64, rec.ETag)
		if decErr == nil {
			return nil
		}
		if errors.Is(decErr, ErrETagMismatch) {
			lastErr = decErr
			continue
		}
		return fmt.Errorf("ledger: decrement best-effort: %w", decErr)
	}
	if lastErr != nil {
		return fmt.Errorf("ledger: decrement best-effort failed after %d retries: %w", bl.maxRetries, lastErr)
	}
	return fmt.Errorf("ledger: decrement best-effort failed after %d retries", bl.maxRetries)
}

// addWithRetry adds amountMicro back to the balance (best-effort refund).
func (bl *BalanceLimiter) addWithRetry(ctx context.Context, accountID string, amountMicro int64) error {
	for attempt := 0; attempt <= bl.maxRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(bl.baseDelay * (1 << uint(attempt-1))):
			}
		}
		rec, err := bl.balances.GetBalance(ctx, accountID)
		if err != nil {
			continue
		}
		_, addErr := bl.balances.AddBalance(ctx, accountID, amountMicro, rec.ETag)
		if addErr == nil {
			return nil
		}
		if errors.Is(addErr, ErrETagMismatch) {
			continue
		}
		return addErr
	}
	return fmt.Errorf("ledger: refund failed after %d retries", bl.maxRetries)
}

func (bl *BalanceLimiter) backoff(ctx context.Context, attempt int) error {
	delay := bl.baseDelay * (1 << uint(attempt-1))
	var jitter time.Duration
	if delay > 0 {
		jitter = time.Duration(mathrand.Int64N(int64(delay)))
	}
	select {
	case <-ctx.Done():
		return fmt.Errorf("ledger: context cancelled: %w", ctx.Err())
	case <-time.After(delay + jitter):
		return nil
	}
}

func generateBalanceID() (string, error) {
	b := make([]byte, 16)
	if _, err := cryptorand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
