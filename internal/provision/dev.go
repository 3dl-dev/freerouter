// Package provision supplies a meter.Provisioner backed by the in-repo metering
// library's *Runtime (github.com/3dl-dev/freerouter/metering). It is the self-serve signup
// + TEST-FUNDS top-up backing for the marketplace foundation (freerouter-ecb,
// rel-0.2): a new visitor mints a nested tenant + key and credits its sub-wallet, all
// THROUGH the metering library's account + ledger stores (a REAL, durable backend such as
// SQLite) — product code stands up no tenant table and no balance column.
//
// METERING-LIB GAP (partially closed, freerouter-80f): the library's *Runtime now exposes a
// first-class Credit deposit (money-in through the ledger under its ETag CAS), so
// the top-up no longer reaches a store directly. One workaround remains: each tenant
// is provisioned as its OWN billing terminus (SeedBillingRoot) rather than a
// nested-yet-own-wallet node, because the public harness API cannot express
// parent + billing-provider in one create — pending the metering library gaining a
// first-class Provision on metering.Meter. This backing is dev/test funds ONLY — it never
// touches a payment processor.
package provision

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"

	"github.com/3dl-dev/freerouter/metering"

	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// ProviderAccountPrefix is the metering-library account-id namespace that MARKS a tenant as a
// supply-side (provider) participant (two-sided-supply §3.1). It is the marker itself:
// a provider account id is "provider-<slug>-<rand>", persisted in the metering library's
// durable account store like any tenant id, so IsProvider resolves the flag through the seam
// and it survives a restart — product code stands up no provider table to hold it.
//
// METERING-LIB GAP (flagged, not side-fixed): the library's identity.Role enum has no
// first-class "provider" role, and its account create exposes no free-form marker field, so the
// namespace IS the marker today. The cleaner long-term shape is a first-class provider
// attribute on the tenant record (analogous to the Provision/TopUp gap this package already
// flags); until the metering library gains one, the account namespace is the resolvable marker.
const ProviderAccountPrefix = "provider"

// DevProvisioner implements meter.Provisioner over the in-repo metering library's dev
// runtime. It holds NO tenant or balance state of its own — every account, key, and
// balance lives in the metering library's stores inside dev. The mutex serializes the
// read-modify-write top-up against the library's optimistic-concurrency ledger.
type DevProvisioner struct {
	dev    *metering.Runtime
	meter  frmeter.Meter
	parent string
	prefix string

	mu sync.Mutex
}

// Option customizes a DevProvisioner.
type Option func(*DevProvisioner)

// WithParentAccountID records the parent account each minted key is nested under (for
// oracle-mirrored parent display + the moat's nesting story). The provisioned account
// is still its own billing terminus; this sets the key's ParentAccountID. Defaults to
// empty (root-level).
func WithParentAccountID(parent string) Option {
	return func(p *DevProvisioner) { p.parent = parent }
}

// WithAccountPrefix sets the id prefix for provisioned accounts (default "tenant").
func WithAccountPrefix(prefix string) Option {
	return func(p *DevProvisioner) { p.prefix = prefix }
}

// NewDev builds a DevProvisioner over the given linked meter harness. meter is
// freerouter's seam over the SAME runtime, used to read balances back after a top-up
// so the returned number is sourced from the seam, not recomputed here.
func NewDev(dev *metering.Runtime, meter frmeter.Meter, opts ...Option) *DevProvisioner {
	p := &DevProvisioner{dev: dev, meter: meter, prefix: "tenant"}
	for _, o := range opts {
		o(p)
	}
	return p
}

// Signup provisions a new tenant with its own (empty) metered sub-wallet and mints a
// Bearer key for it, entirely through the metering library's stores.
func (p *DevProvisioner) Signup(ctx context.Context, displayName string) (frmeter.SignupResult, error) {
	return p.signup(ctx, displayName, p.prefix)
}

// SignupProvider provisions a tenant flagged as a supply-side (provider) participant. It
// is the SAME account + key create as Signup, differing only in the account
// NAMESPACE (ProviderAccountPrefix) that marks the tenant as a provider — the marker
// lives on the metering-library tenant, so product code stores no provider table
// (two-sided-supply §3.1 / §4.2 step 1). The earning/payout rail is a separate, reserved item.
func (p *DevProvisioner) SignupProvider(ctx context.Context, displayName string) (frmeter.SignupResult, error) {
	return p.signup(ctx, displayName, ProviderAccountPrefix)
}

// IsProvider reports whether an already-resolved tenant is a supply-side provider
// participant, by reading the provider marker (the account namespace) off the TenantRef
// that Meter.Resolve produced from the metering library's durable store. Product code holds
// no provider table; the flag is the metering-library tenant's own, resolved through the seam.
func (p *DevProvisioner) IsProvider(_ context.Context, t frmeter.TenantRef) (bool, error) {
	id := t.AccountID()
	if id == "" {
		return false, fmt.Errorf("provision: cannot resolve provider marker on an unresolved tenant")
	}
	return strings.HasPrefix(id, ProviderAccountPrefix+"-"), nil
}

// signup mints a new nested tenant under the given account-id prefix, entirely through
// the metering library's stores (account create + key mint). The prefix is the only knob that
// distinguishes a consumer signup from a provider signup — the tenancy write is identical.
func (p *DevProvisioner) signup(ctx context.Context, displayName, prefix string) (frmeter.SignupResult, error) {
	accountID, err := p.newAccountID(displayName, prefix)
	if err != nil {
		return frmeter.SignupResult{}, err
	}
	key, err := newFreerouterKey()
	if err != nil {
		return frmeter.SignupResult{}, err
	}

	// Provision the account as its own billing terminus (prepaid, zero floor, empty
	// balance). This is the metering library's account+ledger create — product code defines
	// no account of its own.
	if err := p.dev.SeedBillingRoot(ctx, accountID, "sandbox", 0, 0); err != nil {
		return frmeter.SignupResult{}, fmt.Errorf("provision: seed tenant %q: %w", accountID, err)
	}
	// Mint the tenant's key, nested (for display) under the operator parent. Unlimited
	// per-key budget — the sub-wallet balance is the only spend gate for a self-serve
	// tenant.
	if err := p.dev.MintKey(ctx, key, accountID, p.parent, metering.RoleTenant, 0, 0); err != nil {
		return frmeter.SignupResult{}, fmt.Errorf("provision: mint key for %q: %w", accountID, err)
	}

	return frmeter.SignupResult{
		AccountID:       accountID,
		ParentAccountID: p.parent,
		Bearer:          key,
	}, nil
}

// TopUp credits the resolved tenant's sub-wallet with amountMicro µUSD of TEST funds.
//
// It resolves the tenant's billing terminus through the seam (meter.Balance), then
// credits the metering library's ledger store. The credit reaches Dev.Balances.AddBalance
// directly because no seam/Dev deposit method exists yet (the flagged metering-lib gap). The
// read-modify-write is serialized under p.mu and threads the balance ETag so the
// library's ledger optimistic-concurrency check passes. NO payment processor is touched.
func (p *DevProvisioner) TopUp(ctx context.Context, t frmeter.TenantRef, amountMicro int64) (frmeter.Balance, error) {
	if amountMicro <= 0 {
		return frmeter.Balance{}, fmt.Errorf("provision: top-up amount must be positive, got %d", amountMicro)
	}

	// Resolve the tenant's billing terminus through the seam (freerouter reads balances
	// only through the meter; it never resolves tenancy itself).
	bal, err := p.meter.Balance(ctx, t)
	if err != nil {
		return frmeter.Balance{}, fmt.Errorf("provision: read wallet: %w", err)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	// Credit the ledger through the library's first-class deposit (money-in
	// under its own ETag CAS) — the same ledger store the meter debits at settle.
	// Product code stores nothing; it deposits into the metering library's ledger. Test top-up
	// is non-idempotent (empty reference) — each call is a fresh deposit.
	if err := p.dev.Credit(ctx, bal.BillingAccountID, amountMicro, ""); err != nil {
		return frmeter.Balance{}, fmt.Errorf("provision: credit test funds: %w", err)
	}

	// Re-read the new balance THROUGH the seam so the returned figure is the ledger's,
	// sourced the same way GET /credits sources it.
	return p.meter.Balance(ctx, t)
}

// AccrueProviderEarning credits a PROVIDER tenant's earning balance by amountMicro µUSD —
// the supply-side money leg (two-sided-supply §3.2 leg 3). It is the MINIMAL wrapper over
// the library's EXISTING deposit (dev.Credit, the same money-in primitive TopUp uses under its
// own ETag CAS): product code reimplements NO metering and holds NO earning ledger — the
// provider's growing metering-library sub-wallet balance IS the accrual.
//
// providerAccountID is a metering-library account id (the descriptor owner from descstore.OwnerOf). A
// provider account is provisioned as its OWN billing terminus (SignupProvider →
// SeedBillingRoot), so the account id is the balance key Credit takes directly — no tenant
// resolution needed. NO payment processor is touched; this is internal accrual, not the
// reserved disbursement rail (0.4).
func (p *DevProvisioner) AccrueProviderEarning(ctx context.Context, providerAccountID string, amountMicro int64) error {
	if amountMicro <= 0 {
		return fmt.Errorf("provision: provider earning must be positive, got %d", amountMicro)
	}
	if providerAccountID == "" {
		return fmt.Errorf("provision: provider earning needs a provider account id")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// Accrual is non-idempotent (empty reference): each settled request accrues its own
	// share into the provider's growing sub-wallet.
	if err := p.dev.Credit(ctx, providerAccountID, amountMicro, ""); err != nil {
		return fmt.Errorf("provision: accrue provider earning to %q: %w", providerAccountID, err)
	}
	return nil
}

// CreditWallet deposits amountMicro µUSD into an already-resolved billing account (a
// captured payment's money-in leg) and returns the updated balance. Unlike TopUp it takes
// a billing account id, not a TenantRef — the payment webhook carries metadata.account_id,
// not a bearer — so it credits the account id directly, resolving no tenancy (like
// AccrueProviderEarning). reference is the opaque idempotency key: a redelivered webhook
// carrying the same reference credits EXACTLY ONCE, the guard enforced inside the metering
// library's ledger CAS transaction — product code stands up no dedup table. NO payment processor is
// touched here; this is the ledger leg the webhook receiver orchestrates on top of.
func (p *DevProvisioner) CreditWallet(ctx context.Context, billingAccountID string, amountMicro int64, reference string) (frmeter.Balance, error) {
	if amountMicro <= 0 {
		return frmeter.Balance{}, fmt.Errorf("provision: credit amount must be positive, got %d", amountMicro)
	}
	if billingAccountID == "" {
		return frmeter.Balance{}, fmt.Errorf("provision: credit wallet needs a billing account id")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.dev.Credit(ctx, billingAccountID, amountMicro, reference); err != nil {
		return frmeter.Balance{}, fmt.Errorf("provision: credit wallet %q: %w", billingAccountID, err)
	}
	// Read the updated balance back from the ledger, sourced the same way GET /credits
	// sources it — by account id, not recomputed here.
	bal, err := p.dev.BalanceOf(ctx, billingAccountID)
	if err != nil {
		return frmeter.Balance{}, fmt.Errorf("provision: read wallet after credit: %w", err)
	}
	return bal, nil
}

// Disburse withdraws amountMicro µUSD from a provider account's accrued balance — the
// ledger leg of a payout, the inverse of AccrueProviderEarning. A provider account is its
// own billing terminus, so providerAccountID is the balance key directly (no tenant
// resolution). It refuses to drive the balance below zero (a payout can never exceed the
// accrued balance; frmeter surfaces this as insufficient funds) and is reference-
// idempotent (a retried payout withdraws exactly once). NO payment processor is touched;
// moving real money to an external account is a separate, operator-reserved rail.
func (p *DevProvisioner) Disburse(ctx context.Context, providerAccountID string, amountMicro int64, reference string) error {
	if amountMicro <= 0 {
		return fmt.Errorf("provision: disburse amount must be positive, got %d", amountMicro)
	}
	if providerAccountID == "" {
		return fmt.Errorf("provision: disburse needs a provider account id")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.dev.Debit(ctx, providerAccountID, amountMicro, reference); err != nil {
		return fmt.Errorf("provision: disburse from %q: %w", providerAccountID, err)
	}
	return nil
}

// MintSubKey mints a NEW key resolving to an EXISTING tenant account — a named sub-key that
// SHARES that account's sub-wallet (OpenRouter's "multiple keys, one account" model). It is
// the metering library's key mint (Runtime.MintKey) with accountID = the caller's own account,
// so the minted key's token hash is distinct while the billing terminus is unchanged. An
// optional monthlyLimitUSD caps this key's own monthly spend (SpendingLimiter is per-token-hash).
// The raw key is returned EXACTLY ONCE (C-19); its token hash is the stable non-secret id.
func (p *DevProvisioner) MintSubKey(ctx context.Context, tenantAccountID, parentAccountID string, monthlyLimitUSD int) (string, string, error) {
	if tenantAccountID == "" {
		return "", "", fmt.Errorf("provision: sub-key needs a tenant account id")
	}
	if monthlyLimitUSD < 0 {
		return "", "", fmt.Errorf("provision: sub-key limit must not be negative, got %d", monthlyLimitUSD)
	}
	key, err := newFreerouterKey()
	if err != nil {
		return "", "", err
	}
	if err := p.dev.MintKey(ctx, key, tenantAccountID, parentAccountID, metering.RoleTenant, 0, monthlyLimitUSD); err != nil {
		return "", "", fmt.Errorf("provision: mint sub-key for %q: %w", tenantAccountID, err)
	}
	return key, metering.HashToken(key), nil
}

// ListSubKeys lists every key (revoked included) resolving to the tenant account, joined with
// each key's settled usage summed from the linked meter's recorded events by key-hash prefix.
// It returns NON-SECRET posture only (token hash, per-key limit, disabled, usage) — never a raw
// token (C-19). Product code stores no key table; this relays the metering library's own listing.
func (p *DevProvisioner) ListSubKeys(ctx context.Context, tenantAccountID string) ([]frmeter.SubKey, error) {
	if tenantAccountID == "" {
		return nil, fmt.Errorf("provision: list sub-keys needs a tenant account id")
	}
	infos, err := p.dev.ListKeys(ctx, tenantAccountID)
	if err != nil {
		return nil, err
	}
	// Sum settled cost per key-hash prefix from the linked meter's recorded events (the events
	// carry the first 8 hex of the token hash + the settled CostUSD). Read-through only.
	usageByPrefix := map[string]float64{}
	for _, ev := range p.dev.RecordedEvents() {
		if ev.AccountID != tenantAccountID {
			continue
		}
		usageByPrefix[ev.KeyHashPrefix] += ev.CostUSD
	}
	out := make([]frmeter.SubKey, 0, len(infos))
	for _, ki := range infos {
		prefix := ki.TokenHash
		if len(prefix) > 8 {
			prefix = prefix[:8]
		}
		out = append(out, frmeter.SubKey{
			TokenHash: ki.TokenHash,
			LimitUSD:  ki.MonthlyBudget,
			Disabled:  ki.Revoked,
			UsageUSD:  usageByPrefix[prefix],
			CreatedAt: ki.CreatedAt,
		})
	}
	return out, nil
}

// RevokeSubKey marks the key with the given token hash revoked (one-way SOFT disable) through
// the metering library (Runtime.RevokeKey) — the key stays listed as disabled. freerouter revokes
// no key of its own.
func (p *DevProvisioner) RevokeSubKey(ctx context.Context, tokenHash string) error {
	if tokenHash == "" {
		return fmt.Errorf("provision: revoke sub-key needs a token hash")
	}
	return p.dev.RevokeKey(ctx, tokenHash)
}

// DeleteSubKey HARD-removes the key with the given token hash through the metering library
// (Runtime.DeleteKey) — it disappears from the listing. freerouter deletes no key of its own.
func (p *DevProvisioner) DeleteSubKey(ctx context.Context, tokenHash string) error {
	if tokenHash == "" {
		return fmt.Errorf("provision: delete sub-key needs a token hash")
	}
	return p.dev.DeleteKey(ctx, tokenHash)
}

// RegisterBYOKey scopes a BYO provider secret to a tenant node through the metering
// library's credential resolver (Runtime.RegisterBYO) — the opt-in self-host custody where
// the tenant pays its own provider and a settled request records is_byok=true. It is
// WRITE-ONLY (C-19): the secret can be set but is never read back; no method on this
// provisioner returns a stored BYO secret. Product code stores nothing — the secret lives
// in the metering library's resolver and materializes only at egress inside resolve().
//
// NOTE (durability): the library's operator + BYO credentials live in the resolver's
// in-memory map (Runtime docs: "Operator config (credentials, prices) is NOT persisted — it
// is re-seeded at boot from the host's config"). A key registered at runtime is therefore
// held for the process lifetime and is NOT durable across a restart, exactly like an
// operator credential. Durable BYO custody is a metering-library store addition
// (flagged, not side-fixed here — freerouter-byok-durable).
func (p *DevProvisioner) RegisterBYOKey(_ context.Context, tenantAccountID, vendor, secret string) error {
	if tenantAccountID == "" {
		return fmt.Errorf("provision: byok needs a tenant account id")
	}
	if vendor == "" {
		return fmt.Errorf("provision: byok needs a vendor")
	}
	if secret == "" {
		return fmt.Errorf("provision: byok needs a non-empty key")
	}
	p.dev.RegisterBYO(tenantAccountID, vendor, secret)
	return nil
}

// ListBYOVendors lists the vendor names a tenant node has a BYO key registered for, read
// through the metering library (Runtime.BYOVendors). It returns vendor NAMES ONLY — never a
// secret (C-19); the library exposes no BYO-secret read path. Product code holds no
// credential table; this relays the library's own listing.
func (p *DevProvisioner) ListBYOVendors(_ context.Context, tenantAccountID string) ([]string, error) {
	if tenantAccountID == "" {
		return nil, fmt.Errorf("provision: byok list needs a tenant account id")
	}
	return p.dev.BYOVendors(tenantAccountID), nil
}

// newAccountID derives a unique, url-safe account id under the given prefix from an
// optional display name plus random entropy, so concurrent signups never collide.
func (p *DevProvisioner) newAccountID(displayName, prefix string) (string, error) {
	b := make([]byte, 6)
	if _, err := cryptorand.Read(b); err != nil {
		return "", fmt.Errorf("provision: account id entropy: %w", err)
	}
	suffix := hex.EncodeToString(b)
	if slug := slugify(displayName); slug != "" {
		return fmt.Sprintf("%s-%s-%s", prefix, slug, suffix), nil
	}
	return fmt.Sprintf("%s-%s", prefix, suffix), nil
}

// slugify reduces a display name to a short lowercase-alphanumeric-and-dash slug (max
// 24 chars) for a readable account id. Empty in → empty out.
func slugify(s string) string {
	out := make([]rune, 0, len(s))
	prevDash := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			out = append(out, r)
			prevDash = false
		case r >= 'A' && r <= 'Z':
			out = append(out, r+('a'-'A'))
			prevDash = false
		case (r == ' ' || r == '-' || r == '_') && !prevDash && len(out) > 0:
			out = append(out, '-')
			prevDash = true
		}
		if len(out) >= 24 {
			break
		}
	}
	// Trim a trailing dash.
	for len(out) > 0 && out[len(out)-1] == '-' {
		out = out[:len(out)-1]
	}
	return string(out)
}

// newFreerouterKey mints a well-formed freerouter Bearer key ("fr-sk-" + 32 hex),
// the format the linked resolver accepts. The prefix is not load-bearing — the
// resolver validates any "<name>-sk-" prefix and looks keys up by SHA-256 hash — so
// this is a product-surface choice: freerouter keys must not leak the forge brand.
func newFreerouterKey() (string, error) {
	b := make([]byte, 16)
	if _, err := cryptorand.Read(b); err != nil {
		return "", fmt.Errorf("provision: key entropy: %w", err)
	}
	return "fr-sk-" + hex.EncodeToString(b), nil
}

// Compile-time proof that DevProvisioner satisfies the seam.
var _ frmeter.Provisioner = (*DevProvisioner)(nil)
