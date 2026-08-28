package ledger

import (
	"context"
	"fmt"
	"math"
	"sync"
)

// MemoryBalanceStore is an in-memory single-pool BalanceStore. ETags are string
// representations of a per-record generation counter. Safe for concurrent use.
type MemoryBalanceStore struct {
	mu      sync.RWMutex
	records map[string]*balanceEntry // key = accountID
	applied map[string]struct{}      // set of applied idempotency references, key = accountID+"\x00"+reference
}

type balanceEntry struct {
	accountID string
	value     int64 // µUSD
	gen       uint64
}

func (e *balanceEntry) etag() string { return fmt.Sprintf("%d", e.gen) }

// NewMemoryBalanceStore creates an empty MemoryBalanceStore.
func NewMemoryBalanceStore() *MemoryBalanceStore {
	return &MemoryBalanceStore{
		records: make(map[string]*balanceEntry),
		applied: make(map[string]struct{}),
	}
}

// refKey composes the applied-references set key. Idempotency is scoped per account:
// a reference dedupes within its own account.
func refKey(accountID, reference string) string { return accountID + "\x00" + reference }

// GetBalance implements BalanceStore.
func (s *MemoryBalanceStore) GetBalance(_ context.Context, accountID string) (BalanceRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.records[accountID]
	if !ok {
		return BalanceRecord{}, ErrBalanceNotFound
	}
	return BalanceRecord{AccountID: e.accountID, BalanceMicro: e.value, ETag: e.etag()}, nil
}

// InitBalance implements BalanceStore.
func (s *MemoryBalanceStore) InitBalance(_ context.Context, accountID string, initialMicro int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.records[accountID]; exists {
		return fmt.Errorf("ledger: balance already exists for account %q", accountID)
	}
	s.records[accountID] = &balanceEntry{accountID: accountID, value: initialMicro, gen: 1}
	return nil
}

// DecrementBalance implements BalanceStore.
func (s *MemoryBalanceStore) DecrementBalance(_ context.Context, accountID string, amountMicro int64, floor int64, etag string) (BalanceRecord, error) {
	if amountMicro < 0 {
		return BalanceRecord{}, fmt.Errorf("ledger: amountMicro must be >= 0, got %d", amountMicro)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, exists := s.records[accountID]
	if !exists {
		return BalanceRecord{}, ErrBalanceNotFound
	}
	if e.etag() != etag {
		return BalanceRecord{}, ErrETagMismatch
	}
	newValue := e.value - amountMicro
	if newValue < floor {
		return BalanceRecord{}, ErrBalanceDepleted
	}
	e.value = newValue
	e.gen++
	return BalanceRecord{AccountID: e.accountID, BalanceMicro: e.value, ETag: e.etag()}, nil
}

// AddBalance implements BalanceStore.
func (s *MemoryBalanceStore) AddBalance(_ context.Context, accountID string, amountMicro int64, etag string) (BalanceRecord, error) {
	if amountMicro < 0 {
		return BalanceRecord{}, fmt.Errorf("ledger: amountMicro must be >= 0, got %d", amountMicro)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, exists := s.records[accountID]
	if !exists {
		return BalanceRecord{}, ErrBalanceNotFound
	}
	if e.etag() != etag {
		return BalanceRecord{}, ErrETagMismatch
	}
	e.value += amountMicro
	e.gen++
	return BalanceRecord{AccountID: e.accountID, BalanceMicro: e.value, ETag: e.etag()}, nil
}

// AddBalanceRef implements BalanceStore.
func (s *MemoryBalanceStore) AddBalanceRef(_ context.Context, accountID string, amountMicro int64, reference, etag string) (BalanceRecord, bool, error) {
	if amountMicro < 0 {
		return BalanceRecord{}, false, fmt.Errorf("ledger: amountMicro must be >= 0, got %d", amountMicro)
	}
	return s.applyRef(accountID, amountMicro, math.MinInt64, reference, etag)
}

// SubtractBalanceRef implements BalanceStore (floored-at-zero debit).
func (s *MemoryBalanceStore) SubtractBalanceRef(_ context.Context, accountID string, amountMicro int64, reference, etag string) (BalanceRecord, bool, error) {
	if amountMicro < 0 {
		return BalanceRecord{}, false, fmt.Errorf("ledger: amountMicro must be >= 0, got %d", amountMicro)
	}
	return s.applyRef(accountID, -amountMicro, 0, reference, etag)
}

// applyRef is the shared atomic reference-idempotent mutation behind AddBalanceRef and
// SubtractBalanceRef: under the single write lock it (1) short-circuits a duplicate
// non-empty reference to a no-op BEFORE the ETag check, (2) verifies the ETag, (3)
// applies delta subject to the floor (ErrBalanceDepleted if it would drop below), and
// (4) records the reference — all indivisibly, so no crash/redelivery double-applies.
func (s *MemoryBalanceStore) applyRef(accountID string, deltaMicro, floor int64, reference, etag string) (BalanceRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, exists := s.records[accountID]
	if !exists {
		return BalanceRecord{}, false, ErrBalanceNotFound
	}
	if reference != "" {
		if _, done := s.applied[refKey(accountID, reference)]; done {
			// Already applied — no-op, regardless of the (possibly stale) ETag.
			return BalanceRecord{AccountID: e.accountID, BalanceMicro: e.value, ETag: e.etag()}, false, nil
		}
	}
	if e.etag() != etag {
		return BalanceRecord{}, false, ErrETagMismatch
	}
	newValue := e.value + deltaMicro
	if newValue < floor {
		return BalanceRecord{}, false, ErrBalanceDepleted
	}
	e.value = newValue
	e.gen++
	if reference != "" {
		s.applied[refKey(accountID, reference)] = struct{}{}
	}
	return BalanceRecord{AccountID: e.accountID, BalanceMicro: e.value, ETag: e.etag()}, true, nil
}
