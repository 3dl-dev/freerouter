package tenant

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// MemoryAccountStore is a thread-safe, map-based AccountStore for tests and dev.
type MemoryAccountStore struct {
	mu      sync.RWMutex
	records map[string]AccountRecord
}

// NewMemoryAccountStore creates an empty MemoryAccountStore.
func NewMemoryAccountStore() *MemoryAccountStore {
	return &MemoryAccountStore{records: make(map[string]AccountRecord)}
}

// Get returns the account with the given ID, or ErrAccountNotFound.
func (s *MemoryAccountStore) Get(_ context.Context, accountID string) (AccountRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.records[accountID]
	if !ok {
		return AccountRecord{}, ErrAccountNotFound
	}
	return r, nil
}

// Create inserts a new account record. A billing terminus (non-nil BillingProvider)
// must carry a non-nil SpendingFloor. A non-terminus account must have a billing
// terminus somewhere in its ancestor chain, or it would be permanently orphaned.
func (s *MemoryAccountStore) Create(_ context.Context, record AccountRecord) error {
	if record.IsBillingTerminus() && record.SpendingFloor == nil {
		return ErrMissingFloor
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.records[record.AccountID]; ok {
		return ErrAccountExists
	}
	if record.ParentAccountID != "" {
		if _, err := s.countDepth(record.ParentAccountID); err != nil {
			return fmt.Errorf("tenant: depth validation: %w", err)
		}
		if !record.IsBillingTerminus() && !s.hasTerminusAncestor(record.ParentAccountID) {
			return ErrNoBillingTerminus
		}
	} else if !record.IsBillingTerminus() {
		// Root account with no parent and no BillingProvider: permanently orphaned.
		return ErrNoBillingTerminus
	}
	record.CreatedAt = now
	record.UpdatedAt = now
	s.records[record.AccountID] = record
	return nil
}

// IsDisabled returns true if the account has Disabled=true.
func (s *MemoryAccountStore) IsDisabled(_ context.Context, accountID string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.records[accountID]
	if !ok {
		return false, ErrAccountNotFound
	}
	return r.Disabled, nil
}

// ResolveBillingAccount walks up the ParentAccountID chain to the billing terminus.
func (s *MemoryAccountStore) ResolveBillingAccount(_ context.Context, accountID string) (AccountRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	visited := make(map[string]struct{})
	current := accountID
	for {
		if _, seen := visited[current]; seen {
			return AccountRecord{}, ErrCyclicAccountTree
		}
		visited[current] = struct{}{}
		r, ok := s.records[current]
		if !ok {
			return AccountRecord{}, ErrAccountNotFound
		}
		if r.IsBillingTerminus() {
			return r, nil
		}
		if r.ParentAccountID == "" {
			return AccountRecord{}, ErrNoBillingTerminus
		}
		current = r.ParentAccountID
	}
}

// countDepth returns hops from accountID up to the root (0 = root). Caller holds the lock.
func (s *MemoryAccountStore) countDepth(accountID string) (int, error) {
	visited := make(map[string]struct{})
	current := accountID
	depth := 0
	for {
		if _, seen := visited[current]; seen {
			return 0, ErrCyclicAccountTree
		}
		visited[current] = struct{}{}
		r, ok := s.records[current]
		if !ok {
			return 0, ErrAccountNotFound
		}
		if r.ParentAccountID == "" {
			return depth, nil
		}
		current = r.ParentAccountID
		depth++
	}
}

// hasTerminusAncestor reports whether startID or any ancestor is a billing terminus.
// Caller holds the lock.
func (s *MemoryAccountStore) hasTerminusAncestor(startID string) bool {
	visited := make(map[string]struct{})
	current := startID
	for {
		if _, seen := visited[current]; seen {
			return false
		}
		visited[current] = struct{}{}
		r, ok := s.records[current]
		if !ok {
			return false
		}
		if r.IsBillingTerminus() {
			return true
		}
		if r.ParentAccountID == "" {
			return false
		}
		current = r.ParentAccountID
	}
}
