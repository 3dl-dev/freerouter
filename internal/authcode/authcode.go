// Package authcode is freerouter's in-process, short-lived, single-use PENDING
// AUTHORIZATION-CODE store for the OpenRouter-parity OAuth PKCE key-authorization flow
// (POST /auth/keys/code → POST /auth/keys). A signed-in user's approval issues a random
// authorization code bound to a PKCE code_challenge (+ the resolving tenant's account and an
// optional key-limit); a third-party app later redeems that code, plus the matching
// code_verifier, for a freshly minted API key.
//
// BOUNDARY — this is NOT the ledger, NOT a key table, and NOT tenancy. It holds only the
// TRANSIENT binding {code → code_challenge, account} needed to bridge the two legs of one PKCE
// exchange. The KEY itself is never stored here — it is minted at redemption time through the
// metering library (via the Provisioner seam) and returned to the caller exactly once (C-19).
// Because it holds no money and no tenancy it stays in freerouter's product tree, never in
// metering/ (which is extraction-clean).
//
// RESTART-RESET: the store is purely in-memory (a map guarded by one mutex). A process restart
// drops every pending code — an in-flight authorization must simply be restarted. This is safe:
// a code is a SHORT-LIVED (DefaultTTL) transient credential that a user re-issues in seconds,
// not durable state. A durable/shared-across-replicas code store is a later refinement, flagged
// for a horizontally-scaled deployment; the single-process gateway needs none.
//
// SINGLE-USE: Consume atomically removes the code, so a presented code is BURNED whether or not
// PKCE verification then succeeds — replay (a reused code) and brute-forcing a verifier against a
// live code are both structurally impossible. Expiry is enforced on read against an injectable
// clock (deterministic in tests).
package authcode

import (
	cryptorand "crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

// DefaultTTL is how long an issued authorization code stays redeemable. Short by design: a code
// is a transient bridge between the user's approval and the app's immediate exchange, not a
// durable grant. RFC 6749 recommends a code lifetime of at most ten minutes.
const DefaultTTL = 10 * time.Minute

// Pending is the transient binding an issued authorization code carries: the PKCE challenge to
// verify a redeemer's code_verifier against, the resolving tenant's account (+ its display
// parent) the minted key will belong to, and an optional per-key monthly USD limit. It holds NO
// secret — the API key is minted only at redemption and never stored here.
type Pending struct {
	// Challenge is the PKCE code_challenge captured at issue time (base64url, no padding for S256).
	Challenge string
	// Method is the PKCE transform bound to the challenge: "S256" or "plain". The method is fixed
	// at issue and is the authority at redemption — a redeemer cannot downgrade it.
	Method string
	// AccountID / ParentAccountID identify the tenant the minted key resolves to (captured from
	// the authenticated user who approved the authorization).
	AccountID       string
	ParentAccountID string
	// LimitUSD is the optional per-key MONTHLY spend cap (whole USD; 0 = unlimited) to mint the
	// key with.
	LimitUSD int
	// CreatedAt / ExpiresAt bound the code's short life.
	CreatedAt time.Time
	ExpiresAt time.Time
}

// Store is the in-memory pending-code store. Concurrency-safe: Issue (one per approval) and
// Consume (one per redemption) are both guarded by the single mutex; the critical sections are
// tiny map operations, so contention is negligible.
type Store struct {
	mu      sync.Mutex
	pending map[string]Pending
	ttl     time.Duration
	now     func() time.Time
}

// NewStore builds a store with the default TTL and the real wall clock.
func NewStore() *Store {
	return NewStoreWithClock(DefaultTTL, time.Now)
}

// NewStoreWithClock builds a store with an explicit TTL and clock. The injectable clock makes
// expiry deterministically testable (no sleeps); a nil clock falls back to time.Now, a
// non-positive ttl to DefaultTTL.
func NewStoreWithClock(ttl time.Duration, now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &Store{pending: map[string]Pending{}, ttl: ttl, now: now}
}

// Issue mints a random, single-use authorization code bound to the given PKCE challenge/method
// and the resolving tenant's account, and records it as pending for TTL. It returns the code and
// its created-at stamp. The code is high-entropy (128 bits) so it cannot be guessed.
func (s *Store) Issue(challenge, method, accountID, parentAccountID string, limitUSD int) (code string, createdAt time.Time, err error) {
	c, err := newCode()
	if err != nil {
		return "", time.Time{}, err
	}
	now := s.now()
	p := Pending{
		Challenge:       challenge,
		Method:          method,
		AccountID:       accountID,
		ParentAccountID: parentAccountID,
		LimitUSD:        limitUSD,
		CreatedAt:       now,
		ExpiresAt:       now.Add(s.ttl),
	}
	s.mu.Lock()
	s.pending[c] = p
	s.mu.Unlock()
	return c, now, nil
}

// Consume atomically removes the code and returns its pending binding. It is the SINGLE-USE
// gate: the code is deleted on this call whether or not the caller's subsequent PKCE check
// passes, so a code can be presented at most once (replay is rejected as not-found). An unknown
// or already-EXPIRED code returns ok=false (an expired entry is also evicted). The caller then
// verifies the code_verifier against the returned Challenge/Method.
func (s *Store) Consume(code string) (Pending, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pending[code]
	if !ok {
		return Pending{}, false
	}
	delete(s.pending, code)
	if !s.now().Before(p.ExpiresAt) {
		return Pending{}, false
	}
	return p, true
}

// newCode mints a well-formed, high-entropy authorization code ("auth_code_" + 32 hex).
func newCode() (string, error) {
	b := make([]byte, 16)
	if _, err := cryptorand.Read(b); err != nil {
		return "", err
	}
	return "auth_code_" + hex.EncodeToString(b), nil
}
