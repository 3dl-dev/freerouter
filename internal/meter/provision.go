package meter

// provision.go adds freerouter's SELF-SERVE PROVISIONING seam: the two write
// operations a marketplace needs on top of the read/meter seam (Meter) — mint a new
// nested tenant (signup) and credit its sub-wallet (top-up). Both are TENANCY writes,
// so they belong to the metering library, not product code: this interface only NAMES the
// capability; every implementation delegates to the in-repo metering library. Product code
// still stands up NO tenant table and NO balance column — a Provisioner is a thin call into
// the metering library's account + ledger stores, exactly as Meter is a thin call into its
// reserve→settle spine.
//
// It is a SEPARATE, OPTIONAL interface (not folded into Meter) for two reasons:
//   1. The required Meter interface must stay satisfied by *metering.Meter with no
//      shim (seam.go's compile-time proof). metering's production Meter exposes NO
//      provisioning yet — that is the LIB GAP flagged for freerouter-ecb: the metering
//      library should promote Provision + TopUp onto metering.Meter so a production gateway
//      (not just the in-memory dev harness) can self-serve. Until then, the only
//      backing that satisfies this interface is the metering.Dev-backed provisioner
//      (internal/provision), used for the TEST-FUNDS milestone (rel-0.2).
//   2. Provisioning is mounted independently of metered egress: the signup +
//      test-funds top-up surface can light up on a gateway that does not (yet) route
//      real inference.
//
// NO REAL PAYMENT lives here. TopUp credits TEST funds only; the real payment rail
// (Polar/Stripe) is a later, operator-reserved milestone (0.3/0.4). A Provisioner
// implementation MUST NOT reach a payment processor.

import (
	"context"
	"time"
)

// SubKey is the metering view of ONE sub-key minted under a tenant account, for a
// key-management surface (OpenRouter-parity epic #8). It carries the stable, NON-SECRET key
// id (the token hash) plus per-key posture — NEVER the raw token (C-19: the full key is
// returned exactly once, at creation, and never again). freerouter joins its own product
// display metadata (the human name) onto this by TokenHash; the metering library owns the key.
type SubKey struct {
	// TokenHash is the SHA-256 hex digest the key is stored under — a stable, non-secret id
	// (it is one-way; it cannot authenticate). The management surface addresses a key by it.
	TokenHash string
	// LimitUSD is the per-key MONTHLY spend cap in whole USD (0 = unlimited). It maps the
	// oracle key `limit` onto the metering library's existing per-key budget (SpendingLimiter,
	// keyed by token hash) — the closest structural enforcement freerouter already has.
	LimitUSD int
	// Disabled reports the key is revoked (a subsequent Resolve of its bearer is rejected).
	Disabled bool
	// UsageUSD is the settled cost attributed to this key (all-time), summed from the linked
	// meter's recorded usage events by key-hash prefix. Read-through, never computed here.
	UsageUSD float64
	// CreatedAt is when the key was minted (zero when the backing store did not stamp it).
	CreatedAt time.Time
}

// SignupResult is the freshly provisioned tenant handed back to a new visitor: its
// metering-library account id, the parent it was nested under, and the ONE-TIME plaintext
// Bearer key minted for it. The key is returned exactly once (at mint) and never stored by
// freerouter — the visitor signs in with it immediately, statelessly, like any other
// metering-library key.
type SignupResult struct {
	AccountID       string
	ParentAccountID string
	// Bearer is the minted metering-library key. It resolves through the in-repo meter on
	// every subsequent request; freerouter holds no copy.
	Bearer string
}

// Provisioner is the self-serve tenancy write seam. Every method delegates to the
// in-repo metering library; product code models no tenancy of its own.
type Provisioner interface {
	// Signup provisions a NEW nested tenant with its own metered sub-wallet and mints
	// a Bearer key for it. displayName is an optional human label for the tenant; the
	// implementation derives the account id. The new wallet starts empty — the visitor
	// tops it up next. Delegates to the metering library's account store + key minting.
	Signup(ctx context.Context, displayName string) (SignupResult, error)

	// SignupProvider provisions a new nested tenant flagged as a SUPPLY-SIDE (provider)
	// participant — the two-sided-supply §3.1 "a provider is a metering-library tenant node"
	// ruling. It is the SAME metering-library account + key create as Signup; the only
	// difference is a provider MARKER carried on the metering-library tenant (an account
	// namespace, resolved back by IsProvider). One account can be both buyer and seller; the
	// provider role is an attribute of the tenant, NOT a parallel identity and NOT a freerouter
	// table (§4.2 step 1). The wallet ACCRUES earnings rather than only being drawn down; the
	// earning/payout rail itself is a SEPARATE, reserved item (freerouter-656).
	SignupProvider(ctx context.Context, displayName string) (SignupResult, error)

	// IsProvider reports whether an already-resolved tenant is a supply-side provider
	// participant. The provider marker lives on the metering-library tenant (freerouter holds
	// no provider table); this reads it back through the seam — the TenantRef was produced
	// by Meter.Resolve against the metering library's durable store, so a true answer survives a restart.
	IsProvider(ctx context.Context, t TenantRef) (bool, error)

	// TopUp credits the resolved tenant's sub-wallet with amountMicro µUSD of TEST
	// funds and returns the new balance, read back through the meter seam. It debits NO
	// card and touches NO payment processor — real payment is a later, reserved
	// milestone. Delegates to the metering library's ledger.
	TopUp(ctx context.Context, t TenantRef, amountMicro int64) (Balance, error)

	// AccrueProviderEarning credits a PROVIDER tenant's earning balance by amountMicro
	// µUSD — the supply-side money leg (two-sided-supply §3.2 leg 3). It is the MINIMAL
	// seam wrapper over the metering library's EXISTING balance-add (the same money-in
	// primitive TopUp uses); product code reimplements NO metering and stands up no earning
	// ledger of its own — the provider tenant's growing metering-library sub-wallet balance IS
	// the accrued earning. providerAccountID is a metering-library account id (the descriptor
	// owner resolved by descstore.OwnerOf); a provider account is its own billing terminus
	// (provisioned via SignupProvider → SeedBillingRoot), so the account id is the balance key directly.
	//
	// This is ACCRUAL ONLY. Turning an accrued balance into a real external payout
	// (disbursement) is a SEPARATE, operator-reserved rail (0.4) and is NOT part of this
	// method. amountMicro must be positive; a non-positive share is the caller's cue to
	// credit nothing, not to call this. Delegates to the metering library's ledger under its ETag CAS.
	AccrueProviderEarning(ctx context.Context, providerAccountID string, amountMicro int64) error

	// CreditWallet deposits amountMicro µUSD into an ALREADY-RESOLVED billing account and
	// returns the updated balance. It is the money-in leg of a REAL payment (a captured
	// Polar order): the webhook carries a billing account id (metadata.account_id) rather
	// than a TenantRef, so — like AccrueProviderEarning — it credits the account id
	// directly, resolving no tenancy. reference is an opaque idempotency key: a repeated
	// NON-EMPTY reference is an atomic no-op (a redelivered webhook credits exactly once),
	// the guard held inside the metering library's ledger CAS transaction. freerouter stands up
	// NO dedup table of its own — the metering library owns the once-only guarantee. This is
	// the ledger leg ONLY; the Polar webhook verify/parse and the HTTP receiver are a
	// separate, freerouter-owned orchestration layer that calls this. Delegates to the
	// metering library's ledger under its ETag CAS.
	CreditWallet(ctx context.Context, billingAccountID string, amountMicro int64, reference string) (Balance, error)

	// RegisterBYOKey scopes a BYO (bring-your-own) provider secret to a tenant node — the
	// opt-in, pure-self-host custody where the tenant pays its own provider directly and a
	// settled request records is_byok=true. It is a TENANCY/CREDENTIAL write, so it belongs
	// to the metering library: this seam only NAMES the capability; the implementation
	// delegates to the library's credential resolver (Runtime.RegisterBYO). tenantAccountID
	// is the caller's own resolved account id.
	//
	// WRITE-ONLY custody (C-19): the secret can be registered but is NEVER read back. No
	// seam method returns a stored BYO secret; the secret materializes only at egress inside
	// the library's resolve(), never on any tenant-facing surface. freerouter holds no
	// credential store of its own — the secret lives in the metering library.
	RegisterBYOKey(ctx context.Context, tenantAccountID, vendor, secret string) error

	// MintSubKey mints a NEW API key that resolves to an EXISTING tenant account — a named
	// sub-key sharing that account's sub-wallet (the OpenRouter "multiple keys under one
	// account" model, parity epic #8). It delegates to the metering library's key mint
	// (Runtime.MintKey): the new key carries its OWN token hash and an optional per-key
	// MONTHLY budget cap (monthlyLimitUSD, whole USD; 0 = unlimited), enforced per-key by the
	// library's SpendingLimiter. The raw key is returned EXACTLY ONCE here (C-19); the token
	// hash is returned as the stable, non-secret id the caller stores product metadata against.
	// tenantAccountID/parentAccountID are the caller's own resolved account + its display parent.
	MintSubKey(ctx context.Context, tenantAccountID, parentAccountID string, monthlyLimitUSD int) (rawKey, tokenHash string, err error)

	// ListSubKeys lists every key (revoked included) that resolves to a tenant account — the
	// read a management surface renders. It returns each key's NON-SECRET posture (token hash,
	// per-key limit, disabled, settled usage) — NEVER a raw token (C-19). Delegates to the
	// metering library (Runtime.ListKeys) and reads settled per-key usage from its recorded
	// events; product code stands up no key table.
	ListSubKeys(ctx context.Context, tenantAccountID string) ([]SubKey, error)

	// RevokeSubKey marks the key with the given token hash revoked (a one-way SOFT disable): a
	// subsequent Resolve of its bearer is rejected, but the key stays in ListSubKeys marked
	// disabled. It backs PATCH disabled:true. Delegates to the metering library (Runtime.RevokeKey);
	// freerouter revokes no key of its own. Not-found is surfaced as a 404.
	RevokeSubKey(ctx context.Context, tokenHash string) error

	// DeleteSubKey HARD-removes the key with the given token hash — it disappears from
	// ListSubKeys and can never authenticate again (distinct from RevokeSubKey's soft disable).
	// It backs DELETE on the key surface. Delegates to the metering library (Runtime.DeleteKey);
	// freerouter deletes no key of its own. Not-found is surfaced as a 404.
	DeleteSubKey(ctx context.Context, tokenHash string) error

	// ListBYOVendors lists the vendor names a tenant node has a BYO key registered for —
	// vendor NAMES ONLY, never a secret (C-19). It is the read counterpart to RegisterBYOKey
	// for a "which integrations are configured" surface: it reports EXISTENCE, not value.
	// Delegates to the metering library (Runtime.BYOVendors); freerouter stands up no
	// credential table.
	ListBYOVendors(ctx context.Context, tenantAccountID string) ([]string, error)

	// Disburse withdraws amountMicro µUSD from a PROVIDER account's accrued balance — the
	// ledger leg of a payout, the inverse of AccrueProviderEarning. A provider account is
	// its own billing terminus (SignupProvider → SeedBillingRoot), so providerAccountID is
	// the balance key directly, resolving no tenancy. It REFUSES to drive the balance below
	// zero (a payout can never exceed the accrued balance) and is reference-idempotent (a
	// retried payout withdraws exactly once). This is the LEDGER leg ONLY; moving real
	// money to an external connected account (the Polar transfer) is a separate,
	// operator-reserved rail owned by freerouter's payout orchestrator, not this method.
	// Delegates to the metering library's ledger under its ETag CAS.
	Disburse(ctx context.Context, providerAccountID string, amountMicro int64, reference string) error
}
