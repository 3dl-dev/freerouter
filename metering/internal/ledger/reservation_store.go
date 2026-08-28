package ledger

import (
	"context"
	"errors"
	"sync"
	"time"
)

// BalanceReservation records a pre-decremented balance hold for later settlement.
type BalanceReservation struct {
	ID                 string
	BillingAccountID   string
	EstimatedCostMicro int64
	CreatedAt          time.Time
	TTL                time.Duration // if > 0, the reservation expires after TTL from CreatedAt
}

// ErrReservationNotFound is returned when no reservation with the given ID exists.
var ErrReservationNotFound = errors.New("ledger: reservation not found")

// ReservationStore persists balance reservations so they survive process restarts.
// Implementations must be safe for concurrent use.
type ReservationStore interface {
	// Save persists a reservation, overwriting any entry with the same ID.
	Save(ctx context.Context, r BalanceReservation) error
	// Load retrieves a reservation by ID, or ErrReservationNotFound.
	Load(ctx context.Context, id string) (BalanceReservation, error)
	// Delete removes a reservation by ID (idempotent).
	Delete(ctx context.Context, id string) error
	// LoadAndDelete atomically retrieves and removes a reservation under a single
	// lock — the TOCTOU guard against a double-settle. Returns ErrReservationNotFound
	// if absent.
	LoadAndDelete(ctx context.Context, id string) (BalanceReservation, error)
	// ListExpired returns reservations whose CreatedAt+TTL is before cutoff
	// (TTL == 0 never expires).
	ListExpired(ctx context.Context, cutoff time.Time) ([]BalanceReservation, error)
	// List returns all currently stored reservations (for LoadReservations on startup).
	List(ctx context.Context) ([]BalanceReservation, error)
}

// MemoryReservationStore is an in-process ReservationStore backed by a map.
type MemoryReservationStore struct {
	mu   sync.Mutex
	data map[string]BalanceReservation
}

// NewMemoryReservationStore creates an empty MemoryReservationStore.
func NewMemoryReservationStore() *MemoryReservationStore {
	return &MemoryReservationStore{data: make(map[string]BalanceReservation)}
}

func (s *MemoryReservationStore) Save(_ context.Context, r BalanceReservation) error {
	s.mu.Lock()
	s.data[r.ID] = r
	s.mu.Unlock()
	return nil
}

func (s *MemoryReservationStore) Load(_ context.Context, id string) (BalanceReservation, error) {
	s.mu.Lock()
	r, ok := s.data[id]
	s.mu.Unlock()
	if !ok {
		return BalanceReservation{}, ErrReservationNotFound
	}
	return r, nil
}

func (s *MemoryReservationStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	delete(s.data, id)
	s.mu.Unlock()
	return nil
}

func (s *MemoryReservationStore) LoadAndDelete(_ context.Context, id string) (BalanceReservation, error) {
	s.mu.Lock()
	r, ok := s.data[id]
	if ok {
		delete(s.data, id)
	}
	s.mu.Unlock()
	if !ok {
		return BalanceReservation{}, ErrReservationNotFound
	}
	return r, nil
}

func (s *MemoryReservationStore) ListExpired(_ context.Context, cutoff time.Time) ([]BalanceReservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var expired []BalanceReservation
	for _, r := range s.data {
		if r.TTL > 0 && r.CreatedAt.Add(r.TTL).Before(cutoff) {
			expired = append(expired, r)
		}
	}
	return expired, nil
}

func (s *MemoryReservationStore) List(_ context.Context) ([]BalanceReservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]BalanceReservation, 0, len(s.data))
	for _, r := range s.data {
		out = append(out, r)
	}
	return out, nil
}
