package pay

// destination.go is freerouter's PROVIDER PAYOUT-DESTINATION store (freerouter-4ba,
// outcome 11): the minimal place a provider's external Polar connected-account id lives.
// There is no such field on a metering-library tenant, and it is NOT a tenancy attribute — it is a
// freerouter PRODUCT artifact (where a provider wants their money sent), so freerouter owns
// it. This is NOT a ledger or balance table: it holds an opaque external-account id per
// provider, nothing metered.
//
// The REAL connect flow (a provider OAuth-linking their Polar account, verification, KYC)
// is the operator-reserved go-live tail. This store is the seam that flow will write to;
// today set/get is a plain, in-memory stub — enough to orchestrate a payout end-to-end
// against the fake processor and prove the wiring.

import (
	"context"
	"sync"
)

// DestinationStore holds each provider's external payout destination (a Polar connected-
// account id), keyed by the provider's metering-library account id. It is freerouter-owned product
// state, never a metering-library tenancy write and never a ledger.
type DestinationStore interface {
	// SetDestination records connectedAccountID as providerAccountID's payout destination,
	// overwriting any prior value.
	SetDestination(ctx context.Context, providerAccountID, connectedAccountID string) error
	// GetDestination returns the provider's recorded destination and whether one is set.
	GetDestination(ctx context.Context, providerAccountID string) (connectedAccountID string, ok bool, err error)
}

// MemoryDestinationStore is the in-memory stub DestinationStore. It is process-local (a
// stub for the reserved connect flow); a durable backing is future work, not part of this
// outcome. Safe for concurrent use.
type MemoryDestinationStore struct {
	mu    sync.RWMutex
	dests map[string]string
}

// NewMemoryDestinationStore builds an empty in-memory destination store.
func NewMemoryDestinationStore() *MemoryDestinationStore {
	return &MemoryDestinationStore{dests: map[string]string{}}
}

// SetDestination records the provider's payout destination.
func (s *MemoryDestinationStore) SetDestination(_ context.Context, providerAccountID, connectedAccountID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dests[providerAccountID] = connectedAccountID
	return nil
}

// GetDestination returns the provider's recorded destination, if any.
func (s *MemoryDestinationStore) GetDestination(_ context.Context, providerAccountID string) (string, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.dests[providerAccountID]
	return d, ok, nil
}

var _ DestinationStore = (*MemoryDestinationStore)(nil)
