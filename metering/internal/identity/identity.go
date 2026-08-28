// Package identity is the metering library's key/role model plus the API-key
// resolver (forge's identity + auth packages, merged and slimmed per the
// metering-library design §2). It maps an opaque bearer token to a tenant node.
//
// Extraction invariant: this package imports only the standard library.
package identity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// Role represents the access level of an API key.
type Role string

// Tenant role constants.
const (
	RoleRoot    Role = "root"
	RoleAdmin   Role = "admin"
	RoleTenant  Role = "tenant"
	RoleService Role = "service"
	RoleAgent   Role = "agent"
)

// KeyRecord is the identity resolved from an API-key lookup. Slimmed to the fields the
// metering seam uses (design §2 dropped Sovereignty/AllowedModels; RPM/TPM were later
// reinstated for per-key rate limiting, parity epic #10).
type KeyRecord struct {
	// TokenHash is the SHA-256 hex digest of the bearer token.
	TokenHash string

	AccountID       string
	ParentAccountID string
	Role            Role

	// DailyBudget and MonthlyBudget are spend caps in WHOLE US DOLLARS (1 == $1.00),
	// 0 = inherit/unlimited. SpendingLimiter converts them to µUSD.
	DailyBudget   int
	MonthlyBudget int

	// RPM and TPM are per-key rate caps: requests-per-minute and tokens-per-minute.
	// 0 = unlimited on that axis. Enforced by a pre-flight rate gate (parity epic #10),
	// entirely separate from the spend caps above. Generic ints — no product concept.
	RPM int
	TPM int

	CreatedAt time.Time
	Revoked   bool
	RevokedAt *time.Time
}

// Sentinel errors for identity resolution.
var (
	// ErrKeyNotFound is returned when the token is not recognized.
	ErrKeyNotFound = errors.New("identity: key not found")
	// ErrKeyRevoked is returned when the token is known but revoked.
	ErrKeyRevoked = errors.New("identity: key revoked")
	// ErrAccountDisabled is returned when the resolved account is disabled.
	ErrAccountDisabled = errors.New("identity: account disabled")
	// ErrKeyExists is returned by KeyStore.Create on a duplicate hash.
	ErrKeyExists = errors.New("identity: key already exists")
)

// IdentityResolver resolves a bearer token to a KeyRecord.
type IdentityResolver interface {
	Resolve(ctx context.Context, token string) (KeyRecord, error)
}

// KeyStore is the minimal key persistence the resolver + seed path require.
type KeyStore interface {
	// Lookup retrieves a KeyRecord by its token hash. Returns ErrKeyNotFound if
	// absent, ErrKeyRevoked if present but revoked.
	Lookup(ctx context.Context, tokenHash string) (KeyRecord, error)
	// Create stores a new KeyRecord (TokenHash must be set).
	Create(ctx context.Context, record KeyRecord) error
	// ListByAccount returns every key that resolves to the given account — INCLUDING
	// revoked keys, so a management surface can list disabled keys. Order is
	// unspecified. A generic per-account key enumeration; carries no product vocabulary.
	ListByAccount(ctx context.Context, accountID string) ([]KeyRecord, error)
	// Revoke marks the key with the given token hash revoked (a one-way disable): a
	// subsequent Lookup returns ErrKeyRevoked and the resolver rejects the bearer.
	// Returns ErrKeyNotFound if no such key exists. Idempotent on an already-revoked key.
	Revoke(ctx context.Context, tokenHash string) error
	// Delete HARD-removes the key with the given token hash — it disappears from
	// ListByAccount and can never authenticate again. Returns ErrKeyNotFound if absent.
	// (Distinct from Revoke, which keeps the row so a management surface can show it disabled.)
	Delete(ctx context.Context, tokenHash string) error
}

// AccountChecker reports whether an account is disabled — satisfied by the tenant
// store without an import cycle.
type AccountChecker interface {
	IsDisabled(ctx context.Context, accountID string) (bool, error)
}

// APIKeyResolver wraps a KeyStore to implement IdentityResolver for prefix-agnostic
// bearer keys ("<name>-sk-"/"<name>-ak-" + 32 hex; see ValidateKeyFormat).
type APIKeyResolver struct {
	store    KeyStore
	accounts AccountChecker // optional — when non-nil, checks disabled status
}

// NewAPIKeyResolver returns an APIKeyResolver backed by the given KeyStore.
// Pass nil for accounts to skip the account-disabled check.
func NewAPIKeyResolver(store KeyStore, accounts AccountChecker) *APIKeyResolver {
	return &APIKeyResolver{store: store, accounts: accounts}
}

// Resolve implements IdentityResolver. A token failing format validation is treated
// as not-found (it is not one of our keys).
func (r *APIKeyResolver) Resolve(ctx context.Context, token string) (KeyRecord, error) {
	if r.store == nil {
		return KeyRecord{}, ErrKeyNotFound
	}
	if err := ValidateKeyFormat(token); err != nil {
		return KeyRecord{}, ErrKeyNotFound
	}
	rec, err := r.store.Lookup(ctx, HashToken(token))
	if err != nil {
		return KeyRecord{}, err
	}
	if r.accounts != nil {
		disabled, err := r.accounts.IsDisabled(ctx, rec.AccountID)
		if err != nil {
			return KeyRecord{}, fmt.Errorf("identity: account check: %w", err)
		}
		if disabled {
			return KeyRecord{}, ErrAccountDisabled
		}
	}
	return rec, nil
}

// HashToken computes the SHA-256 hex digest of a bearer token. The raw token is
// never stored or logged.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// keyPrefixRe matches any key prefix: lowercase-alphanumeric segments separated by
// hyphens, ending with "-sk-" or "-ak-" (e.g. "acme-sk-", "mallcop-ak-").
var keyPrefixRe = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*-(?:sk|ak)-`)

// ValidateKeyFormat checks that a bearer token matches the expected key format:
// a recognised "<name>-sk-"/"<name>-ak-" prefix followed by exactly 32 hex chars.
func ValidateKeyFormat(token string) error {
	loc := keyPrefixRe.FindStringIndex(token)
	if loc == nil {
		return fmt.Errorf("identity: invalid key format: unrecognised prefix")
	}
	suffix := token[loc[1]:]
	if len(suffix) != 32 {
		return fmt.Errorf("identity: invalid key format: suffix must be 32 hex characters, got %d", len(suffix))
	}
	for _, c := range suffix {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return fmt.Errorf("identity: invalid key format: non-hex character in suffix")
		}
	}
	return nil
}

// Ensure the resolver satisfies the interface at compile time.
var _ IdentityResolver = (*APIKeyResolver)(nil)
