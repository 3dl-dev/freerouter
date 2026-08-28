// Package tenant is the metering library's account model: the infinitely-nested
// tenant tree. An account is a node with an optional ParentAccountID; balance
// debits resolve to the nearest ancestor-or-self carrying a non-nil BillingProvider
// (the billing terminus). This is the domain-neutral factoring of forge's account
// package — the library knows only tenants, not freerouter's vocabulary.
//
// Extraction invariant: this package imports only the standard library.
package tenant

import (
	"context"
	"errors"
	"time"
)

// AccountRecord is one node in the tenant tree.
type AccountRecord struct {
	AccountID       string
	ParentAccountID string  // empty for root accounts
	BillingProvider *string // nil = inherit from parent ("up"); non-nil = billing terminus.
	// Valid non-nil values include "sandbox", "polar", and the sentinel "none"
	// (which bypasses balance enforcement entirely).
	SpendingFloor    *int64 // nil = inherit from billing terminus; non-nil = floor in µUSD (0 = prepaid, negative = tab).
	CreditLimitMicro int64  // max abs negative balance (meaningful when SpendingFloor < 0)
	Disabled         bool   // when true, auth resolvers reject this account

	CreatedAt time.Time
	UpdatedAt time.Time
}

// IsBillingTerminus reports whether this account is a billing terminus.
func (a AccountRecord) IsBillingTerminus() bool { return a.BillingProvider != nil }

// ResolvedFloorMicro returns the spending floor in µUSD (0 when SpendingFloor is nil).
func (a AccountRecord) ResolvedFloorMicro() int64 {
	if a.SpendingFloor != nil {
		return *a.SpendingFloor
	}
	return 0
}

// Sentinel errors.
var (
	ErrAccountNotFound   = errors.New("tenant: not found")
	ErrAccountExists     = errors.New("tenant: already exists")
	ErrNoBillingTerminus = errors.New("tenant: no billing terminus found in ancestor chain")
	ErrCyclicAccountTree = errors.New("tenant: cyclic ParentAccountID detected")
	ErrMissingFloor      = errors.New("tenant: billing terminus must have non-nil SpendingFloor")
)

// AccountStore persists the tenant tree. Implementations must be safe for
// concurrent use.
type AccountStore interface {
	// Get returns the account with the given ID, or ErrAccountNotFound.
	Get(ctx context.Context, accountID string) (AccountRecord, error)
	// Create inserts a new account record.
	Create(ctx context.Context, record AccountRecord) error
	// ResolveBillingAccount walks up the ParentAccountID chain until it finds an
	// account with a non-nil BillingProvider (the billing terminus).
	ResolveBillingAccount(ctx context.Context, accountID string) (AccountRecord, error)
	// IsDisabled reports whether the account is disabled (satisfies the identity
	// AccountChecker structurally).
	IsDisabled(ctx context.Context, accountID string) (bool, error)
}
