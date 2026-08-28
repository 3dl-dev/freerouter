package identity

import (
	"context"
	"sync"
	"time"
)

// MemoryKeyStore is an in-memory KeyStore, safe for concurrent use.
type MemoryKeyStore struct {
	mu   sync.RWMutex
	keys map[string]KeyRecord // keyed by TokenHash
}

// NewMemoryKeyStore creates an empty MemoryKeyStore.
func NewMemoryKeyStore() *MemoryKeyStore {
	return &MemoryKeyStore{keys: make(map[string]KeyRecord)}
}

// Lookup implements KeyStore.
func (s *MemoryKeyStore) Lookup(_ context.Context, tokenHash string) (KeyRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.keys[tokenHash]
	if !ok {
		return KeyRecord{}, ErrKeyNotFound
	}
	if rec.Revoked {
		return KeyRecord{}, ErrKeyRevoked
	}
	return rec, nil
}

// Create implements KeyStore. Returns ErrKeyExists on a duplicate hash.
func (s *MemoryKeyStore) Create(_ context.Context, record KeyRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.keys[record.TokenHash]; exists {
		return ErrKeyExists
	}
	s.keys[record.TokenHash] = record
	return nil
}

// ListByAccount implements KeyStore. Returns every key (revoked included) for the account.
func (s *MemoryKeyStore) ListByAccount(_ context.Context, accountID string) ([]KeyRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []KeyRecord
	for _, rec := range s.keys {
		if rec.AccountID == accountID {
			out = append(out, rec)
		}
	}
	return out, nil
}

// Revoke implements KeyStore. Marks the key revoked (one-way); ErrKeyNotFound if absent.
func (s *MemoryKeyStore) Revoke(_ context.Context, tokenHash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.keys[tokenHash]
	if !ok {
		return ErrKeyNotFound
	}
	if !rec.Revoked {
		rec.Revoked = true
		now := time.Now().UTC()
		rec.RevokedAt = &now
		s.keys[tokenHash] = rec
	}
	return nil
}

// Delete implements KeyStore. Hard-removes the key; ErrKeyNotFound if absent.
func (s *MemoryKeyStore) Delete(_ context.Context, tokenHash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.keys[tokenHash]; !ok {
		return ErrKeyNotFound
	}
	delete(s.keys, tokenHash)
	return nil
}
