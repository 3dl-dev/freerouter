package budget

import (
	"context"
	"fmt"
	"sync"
)

// MemorySpendingStore is an in-memory SpendingStore. Budget counters use a
// per-counter generation ETag; reservations live in a separate map.
type MemorySpendingStore struct {
	mu           sync.RWMutex
	budgets      map[string]*budgetEntry // key = pk+"\x00"+rk
	reservations map[string]Reservation  // key = reservation ID
}

type budgetEntry struct {
	value int64
	gen   uint64
}

func (e *budgetEntry) etag() string { return fmt.Sprintf("%d", e.gen) }

func counterKey(pk, rk string) string { return pk + "\x00" + rk }

// NewMemorySpendingStore creates an empty MemorySpendingStore.
func NewMemorySpendingStore() *MemorySpendingStore {
	return &MemorySpendingStore{
		budgets:      make(map[string]*budgetEntry),
		reservations: make(map[string]Reservation),
	}
}

// GetBudget implements SpendingStore.
func (s *MemorySpendingStore) GetBudget(_ context.Context, pk, rk string) (int64, string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.budgets[counterKey(pk, rk)]
	if !ok {
		return 0, "", nil
	}
	return e.value, e.etag(), nil
}

// DecrementBudget implements SpendingStore.
func (s *MemorySpendingStore) DecrementBudget(_ context.Context, pk, rk string, amountMicro int64, etag string) (int64, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := counterKey(pk, rk)
	e, exists := s.budgets[k]
	if etag == "" {
		return 0, "", ErrConflict
	}
	if !exists || e.etag() != etag {
		return 0, "", ErrConflict
	}
	newValue := e.value - amountMicro
	if newValue < 0 {
		return 0, "", ErrBudgetExceeded
	}
	e.value = newValue
	e.gen++
	return e.value, e.etag(), nil
}

// AddBudget implements SpendingStore.
func (s *MemorySpendingStore) AddBudget(_ context.Context, pk, rk string, amountMicro int64, etag string) (int64, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := counterKey(pk, rk)
	e, exists := s.budgets[k]
	if !exists {
		ne := &budgetEntry{value: amountMicro, gen: 1}
		s.budgets[k] = ne
		return ne.value, ne.etag(), nil
	}
	if etag != "" && e.etag() != etag {
		return 0, "", ErrConflict
	}
	e.value += amountMicro
	e.gen++
	return e.value, e.etag(), nil
}

// SaveReservation implements SpendingStore.
func (s *MemorySpendingStore) SaveReservation(_ context.Context, r Reservation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reservations[r.ID] = r
	return nil
}

// GetReservation implements SpendingStore.
func (s *MemorySpendingStore) GetReservation(_ context.Context, id string) (Reservation, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.reservations[id]
	if !ok {
		return Reservation{}, ErrReservationNotFound
	}
	return r, nil
}

// DeleteReservation implements SpendingStore.
func (s *MemorySpendingStore) DeleteReservation(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.reservations[id]; !ok {
		return ErrReservationNotFound
	}
	delete(s.reservations, id)
	return nil
}
