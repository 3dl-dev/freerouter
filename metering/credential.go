package metering

import (
	"context"
	"sort"
	"sync"

	"github.com/3dl-dev/freerouter/metering/internal/tenant"
)

// CredentialResolver holds provider secrets operator-side and resolves them by
// walking the tenant tree upward. It is the one place a provider secret materializes,
// and only inside resolve() at egress — the leaf never holds a secret and no read
// path returns a registered BYO secret.
type CredentialResolver struct {
	mu       sync.RWMutex
	operator map[string]string            // vendor -> operator-root secret
	byo      map[string]map[string]string // accountID -> vendor -> BYO secret
	accounts tenant.AccountStore
}

// NewCredentialResolver returns a resolver backed by the given account store (used
// for the up-the-tree walk past the requesting key's immediate parent).
func NewCredentialResolver(accounts tenant.AccountStore) *CredentialResolver {
	return &CredentialResolver{
		operator: make(map[string]string),
		byo:      make(map[string]map[string]string),
		accounts: accounts,
	}
}

// SetOperator registers the operator-root secret for a vendor (default custody,
// is_byok=false).
func (c *CredentialResolver) SetOperator(vendor, secret string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.operator[vendor] = secret
}

// RegisterBYO scopes a BYO provider secret to a tenant node (opt-in custody,
// is_byok=true). Write-only from the tenant's side: there is deliberately no method
// that returns a registered BYO secret.
func (c *CredentialResolver) RegisterBYO(accountID, vendor, secret string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byo[accountID] == nil {
		c.byo[accountID] = make(map[string]string)
	}
	c.byo[accountID][vendor] = secret
}

// BYOVendors returns the vendor names for which the given account has a DIRECTLY
// registered BYO credential, sorted for a stable listing. It returns vendor NAMES
// ONLY — never a secret — so it is the one safe read path behind a tenant-facing
// "which integrations are configured" surface. The resolver deliberately exposes NO
// method that returns a stored BYO secret (write-only custody); this preserves that
// invariant by exposing existence, not value. Only the account's OWN registered
// vendors are listed (ancestor-inherited BYO custody is a resolution-time concern of
// resolve(), not a listing this leaf may enumerate).
func (c *CredentialResolver) BYOVendors(accountID string) []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	byVendor := c.byo[accountID]
	if len(byVendor) == 0 {
		return nil
	}
	out := make([]string, 0, len(byVendor))
	for vendor := range byVendor {
		out = append(out, vendor)
	}
	sort.Strings(out)
	return out
}

// resolve walks from the requesting account upward via ParentAccountID. The first
// ancestor (or the tenant itself) with a BYO credential for the vendor wins
// (is_byok=true); otherwise it falls back to operator-root (is_byok=false), else
// ErrNoCredential.
func (c *CredentialResolver) resolve(ctx context.Context, t TenantRef, vendor string) (Credential, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	acct := t.rec.AccountID
	parent := t.rec.ParentAccountID
	visited := make(map[string]bool)
	for acct != "" && !visited[acct] {
		visited[acct] = true
		if byVendor, ok := c.byo[acct]; ok {
			if secret, ok := byVendor[vendor]; ok {
				return Credential{Vendor: vendor, Secret: secret, IsBYOK: true}, nil
			}
		}
		if parent == "" {
			break
		}
		acct = parent
		if c.accounts != nil {
			rec, err := c.accounts.Get(ctx, acct)
			if err != nil {
				parent = ""
			} else {
				parent = rec.ParentAccountID
			}
		} else {
			parent = ""
		}
	}

	if secret, ok := c.operator[vendor]; ok {
		return Credential{Vendor: vendor, Secret: secret, IsBYOK: false}, nil
	}
	return Credential{}, mErr(ErrNoCredential, nil)
}
