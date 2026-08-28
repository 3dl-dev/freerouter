package metering

import (
	"errors"
	"net/http"
	"time"

	"github.com/3dl-dev/freerouter/metering/internal/identity"
)

// Role is the tenant role type. Re-exported so host code can seed keys without
// reaching into the library-internal identity package.
type Role = identity.Role

// Tenant role constants.
const (
	RoleRoot    = identity.RoleRoot
	RoleAdmin   = identity.RoleAdmin
	RoleTenant  = identity.RoleTenant
	RoleService = identity.RoleService
	RoleAgent   = identity.RoleAgent
)

// TenantRef is an opaque handle to a resolved tenant node. The host never inspects
// its interior (no AccountID arithmetic, no parent walking) — the backing KeyRecord
// is unexported so it can only be passed back to the seam.
type TenantRef struct {
	rec identity.KeyRecord
}

// AccountID exposes the resolved account id for read-only attribution/assertion.
// It is NOT a tenancy-modeling hook — the host must not branch billing or credential
// logic on it.
func (t TenantRef) AccountID() string { return t.rec.AccountID }

// ParentAccountID exposes the parent for read-only assertion of nesting.
func (t TenantRef) ParentAccountID() string { return t.rec.ParentAccountID }

// RateLimit exposes the key's configured per-key rate caps (RPM/TPM; 0 = unlimited) for a
// read-only surface such as GET /key. It is display-only provenance, NOT a routing hook —
// the host must not branch egress on it (the enforcement lives in Reserve).
func (t TenantRef) RateLimit() (rpm, tpm int) { return t.rec.RPM, t.rec.TPM }

// Reservation is an opaque handle to an open reserve→settle lifecycle. It carries
// the spending + balance reservation ids, the resolved billing terminus, and the
// generation id minted at Reserve time. All fields are unexported.
type Reservation struct {
	tenant           TenantRef
	spendResID       string // spending reservation id ("" = unlimited key)
	balanceResID     string // balance reservation id ("" = no balance / "none" provider)
	billingAccountID string // resolved billing terminus (may differ from tenant AccountID)
	estMicro         int64
	generationID     string
}

// GenerationID returns the id minted for this completion.
func (r Reservation) GenerationID() string { return r.generationID }

// Usage is the observed provider result the host hands the meter to settle against.
// Token counts come from the provider's usage/final chunk; the meter computes the
// authoritative cost itself.
type Usage struct {
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	ModelID          string // catalog model that served
	Vendor           string
}

// SettledUsage is the seam's settled result for the final usage chunk. CostUSD /
// IsBYOK are authoritative — the host never recomputes them.
type SettledUsage struct {
	CostUSD      float64
	CostMicro    int64
	IsBYOK       bool
	GenerationID string
	InputTokens  int
	OutputTokens int
}

// Balance is the tenant's nested sub-wallet balance, read from the balance store on
// the resolved billing terminus.
type Balance struct {
	BillingAccountID string
	BalanceMicro     int64
	Pools            map[string]int64 // per-pool µUSD; always nil (single-pool)
}

// Credential is the provider secret materialized at egress. The secret is returned
// only here, inside the host's process, and is never surfaced to a tenant-facing
// read. IsBYOK is false for operator-root custody.
type Credential struct {
	Vendor string
	Secret string
	IsBYOK bool
}

// GenerationRecord is the per-request read for one completion.
type GenerationRecord struct {
	GenerationID string
	AccountID    string
	ModelID      string
	Provider     string
	CostUSD      float64
	InputTokens  int
	OutputTokens int
	IsBYOK       bool
	// Timestamp is when the meter recorded the completion.
	Timestamp time.Time
}

// Sentinel errors. Each maps to an oracle-mirrored HTTP status via HTTPStatus.
var (
	// ErrUnauthorized — invalid / unknown / revoked key (401).
	ErrUnauthorized = errors.New("metering: unauthorized")
	// ErrInsufficient — budget cap exceeded OR nested sub-wallet depleted (402).
	ErrInsufficient = errors.New("metering: insufficient funds")
	// ErrNoCredential — no operator-root or BYO credential for the vendor (502).
	ErrNoCredential = errors.New("metering: no provider credential for vendor")
	// ErrNotFound — generation id / balance / unpriceable model not found (404).
	ErrNotFound = errors.New("metering: not found")
	// ErrRateLimited — the key exceeded its per-key RPM/TPM window (429). Raised by the
	// pre-flight rate gate in Reserve, BEFORE any budget/balance pre-decrement, so a
	// rate-limited request touches neither the ledger nor a provider.
	ErrRateLimited = errors.New("metering: rate limited")
)

// RateLimitSnapshot carries the header-shaping state a 429 surfaces (X-RateLimit-* and
// Retry-After). It is attached to the *MeterError for ErrRateLimited and read back via
// RateLimitInfo — the library computes it; the host only formats it onto the wire.
type RateLimitSnapshot struct {
	Limit      int           // request cap in force (X-RateLimit-Limit)
	Remaining  int           // requests remaining in the window (X-RateLimit-Remaining)
	Reset      time.Time     // when the window next frees capacity (X-RateLimit-Reset)
	RetryAfter time.Duration // how long to wait before retrying (Retry-After)
}

// MeterError wraps a sentinel with an oracle-mirrored HTTP status for the relay.
type MeterError struct {
	Status   int
	Sentinel error
	Err      error
	// Rate is set only for ErrRateLimited (429): the window snapshot the host shapes into
	// rate-limit response headers. Nil for every other error.
	Rate *RateLimitSnapshot
}

func (e *MeterError) Error() string {
	if e.Err != nil {
		return e.Sentinel.Error() + ": " + e.Err.Error()
	}
	return e.Sentinel.Error()
}

// Unwrap exposes both the sentinel and any wrapped cause to errors.Is.
func (e *MeterError) Unwrap() []error {
	if e.Err != nil {
		return []error{e.Sentinel, e.Err}
	}
	return []error{e.Sentinel}
}

func statusFor(sentinel error) int {
	switch {
	case errors.Is(sentinel, ErrUnauthorized):
		return http.StatusUnauthorized // 401
	case errors.Is(sentinel, ErrInsufficient):
		return http.StatusPaymentRequired // 402
	case errors.Is(sentinel, ErrNotFound):
		return http.StatusNotFound // 404
	case errors.Is(sentinel, ErrNoCredential):
		return http.StatusBadGateway // 502
	case errors.Is(sentinel, ErrRateLimited):
		return http.StatusTooManyRequests // 429
	default:
		return http.StatusInternalServerError // 500
	}
}

// RateLimitInfo extracts the rate-limit header snapshot from a metering error, reporting
// ok=false when the error is not a rate-limit (429) MeterError. The host uses it to set
// X-RateLimit-* / Retry-After on the 429 relay without importing the library internals.
func RateLimitInfo(err error) (RateLimitSnapshot, bool) {
	var me *MeterError
	if errors.As(err, &me) && me.Rate != nil {
		return *me.Rate, true
	}
	return RateLimitSnapshot{}, false
}

func mErr(sentinel, cause error) *MeterError {
	return &MeterError{Status: statusFor(sentinel), Sentinel: sentinel, Err: cause}
}

// HTTPStatus returns the oracle-mirrored HTTP status carried by a metering error,
// 200 for nil, or 500 when the error is not a *MeterError.
func HTTPStatus(err error) int {
	var me *MeterError
	if errors.As(err, &me) {
		return me.Status
	}
	if err == nil {
		return http.StatusOK
	}
	return http.StatusInternalServerError
}
