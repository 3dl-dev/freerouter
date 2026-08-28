package ledger

import (
	"context"
	"log/slog"
	"time"
)

// DefaultReservationTTL bounds how long a balance reservation may stay open before
// the reconciler treats it as leaked and refunds it. It MUST exceed the slowest
// legitimate request path — otherwise the reconciler refunds a still-in-flight
// reservation and its later Adjust hits ErrReservationNotFound, billing $0. The seam
// asserts StreamMaxDuration (20m) < ReservationTTL (30m).
const DefaultReservationTTL = 30 * time.Minute

// Reconciler sweeps for expired balance reservations and refunds them. Run as a
// background goroutine: go reconciler.Run(ctx).
type Reconciler struct {
	limiter  *BalanceLimiter
	interval time.Duration
}

// NewReconciler creates a Reconciler that sweeps every interval.
func NewReconciler(limiter *BalanceLimiter, interval time.Duration) *Reconciler {
	return &Reconciler{limiter: limiter, interval: interval}
}

// Run starts the reconciliation loop, blocking until ctx is cancelled.
func (r *Reconciler) Run(ctx context.Context) {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.SweepOnce(ctx)
		}
	}
}

// SweepOnce runs a single sweep and returns the number of reservations refunded.
// A concurrent settle that already claimed a reservation makes Refund return
// ErrReservationNotFound — expected, not counted.
func (r *Reconciler) SweepOnce(ctx context.Context) int {
	expired := r.limiter.ExpiredReservations()
	refunded := 0
	for _, resID := range expired {
		if err := r.limiter.Refund(ctx, resID); err != nil {
			slog.WarnContext(ctx, "ledger: reconciler: refund failed", "reservation_id", resID, "error", err)
			continue
		}
		refunded++
	}
	return refunded
}
