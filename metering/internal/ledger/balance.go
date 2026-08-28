// Package ledger is the metering library's money core: nested sub-wallet balances,
// the reserve→settle→refund BalanceLimiter, the reservation store with its atomic
// double-settle guard, the TTL reconciler, and the usage-event query. It is factored from
// forge's billing package, slimmed to the SINGLE-POOL path per the metering-library design
// §2 (the entire multi-pool path is dropped; freerouter never inits pools).
//
// Money is int64 µUSD (1 USD = 1e6 µUSD) and every balance mutation runs under
// ETag CAS. Extraction invariant: this package imports only the standard library
// and the library-internal tenant + usage packages.
package ledger

import (
	"context"
	"errors"
)

var (
	// ErrBalanceDepleted is returned when a decrement would drop the balance below
	// its floor (prepaid credit exhausted or tab limit reached).
	ErrBalanceDepleted = errors.New("ledger: account balance depleted")
	// ErrBalanceNotFound is returned by GetBalance when no record exists.
	ErrBalanceNotFound = errors.New("ledger: balance record not found")
	// ErrETagMismatch is returned on a CAS conflict (concurrent modification).
	ErrETagMismatch = errors.New("ledger: etag mismatch (concurrent modification)")
)

// BalanceRecord holds an account's cash balance in µUSD.
//
// Pools is retained (always nil in freerouter) purely for value-shape compatibility
// with the public Balance type; the ledger only ever runs the single-pool path.
type BalanceRecord struct {
	AccountID    string
	BalanceMicro int64            // µUSD; positive = prepaid credit, negative = tab debt
	Pools        map[string]int64 // always nil (single-pool); kept for shape-compat
	ETag         string           // optimistic-concurrency token
}

// BalanceStore manages account-level cash balances with ETag-based CAS. Callers
// read the current ETag via GetBalance, then pass it to a mutation; on
// ErrETagMismatch they re-read and retry.
type BalanceStore interface {
	// GetBalance returns the current balance + ETag, or ErrBalanceNotFound.
	GetBalance(ctx context.Context, accountID string) (BalanceRecord, error)
	// InitBalance creates a balance record with the given initial µUSD amount.
	// Errors if a record already exists.
	InitBalance(ctx context.Context, accountID string, initialMicro int64) error
	// DecrementBalance atomically decrements by amountMicro, subject to floor.
	// Returns ErrBalanceDepleted if (balance - amount) < floor, ErrETagMismatch on
	// a stale ETag.
	DecrementBalance(ctx context.Context, accountID string, amountMicro int64, floor int64, etag string) (BalanceRecord, error)
	// AddBalance atomically adds amountMicro (credits / refunds). ErrETagMismatch on
	// a stale ETag.
	AddBalance(ctx context.Context, accountID string, amountMicro int64, etag string) (BalanceRecord, error)

	// AddBalanceRef atomically credits amountMicro AND records reference as applied to
	// accountID, so a repeat with the same NON-EMPTY reference is a no-op (exactly-once
	// money-in). The applied-reference check and the balance mutation commit as ONE
	// atomic unit per backend, so a crash or redelivery can never double-credit. An
	// EMPTY reference is non-idempotent: it always applies and records nothing
	// (back-compat for callers that don't dedupe). Returns applied=false with the
	// current balance when reference was already applied; applied=true when the credit
	// was freshly applied. ErrETagMismatch on a stale ETag (caller re-reads and retries);
	// a duplicate reference short-circuits to the no-op BEFORE the ETag check, so a
	// redelivery is idempotent regardless of the ETag the caller carried. amountMicro
	// must be >= 0.
	AddBalanceRef(ctx context.Context, accountID string, amountMicro int64, reference string, etag string) (rec BalanceRecord, applied bool, err error)

	// SubtractBalanceRef atomically debits amountMicro FLOORED AT ZERO — it refuses to
	// drive the balance below zero, returning ErrBalanceDepleted and leaving the balance
	// unchanged, so the never-negative invariant lives IN THE STORE (a payout can never
	// exceed the accrued balance) — AND records reference with the same idempotency and
	// ETag contract as AddBalanceRef. This is the money-OUT primitive. amountMicro must
	// be >= 0.
	SubtractBalanceRef(ctx context.Context, accountID string, amountMicro int64, reference string, etag string) (rec BalanceRecord, applied bool, err error)
}
