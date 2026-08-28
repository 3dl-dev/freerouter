package metering

import (
	"context"
	"errors"
	"fmt"

	"github.com/3dl-dev/freerouter/metering/internal/budget"
	"github.com/3dl-dev/freerouter/metering/internal/identity"
	"github.com/3dl-dev/freerouter/metering/internal/ledger"
	"github.com/3dl-dev/freerouter/metering/internal/ratelimit"
	"github.com/3dl-dev/freerouter/metering/internal/tenant"
	"github.com/3dl-dev/freerouter/metering/internal/usage"
)

// Dev is a fully in-memory wiring of the meter seam over the library's memory
// stores. It boots the nested-tenant meter with nothing mocked at the meter
// boundary — the host drives Dev.Meter and can inspect the same stores for
// assertions. For dev and ground-source tests only; production supplies durable
// stores to Open.
type Dev struct {
	Meter    *Meter
	Keys     *identity.MemoryKeyStore
	Accounts *tenant.MemoryAccountStore
	Balances *ledger.MemoryBalanceStore
	Recorder *usage.MemoryMeter
	Spending *budget.MemorySpendingStore
	Creds    *CredentialResolver
	Prices   *StaticPrices
}

// NewInMemoryDev builds a Dev harness with empty stores. Seed it via SeedBillingRoot
// / SeedChild / MintKey / SetPrice / SetOperatorCredential before driving Meter.
func NewInMemoryDev() *Dev {
	keys := identity.NewMemoryKeyStore()
	accounts := tenant.NewMemoryAccountStore()
	balances := ledger.NewMemoryBalanceStore()
	recorder := usage.NewMemoryMeter()
	spendStore := budget.NewMemorySpendingStore()
	creds := NewCredentialResolver(accounts)
	prices := NewStaticPrices()

	m, err := New(Config{
		Resolver:    identity.NewAPIKeyResolver(keys, accounts),
		Spending:    budget.NewSpendingLimiter(spendStore),
		Balance:     ledger.NewBalanceLimiterMemory(balances, accounts),
		Balances:    balances,
		Accounts:    accounts,
		Recorder:    recorder,
		Lister:      recorder,
		Credentials: creds,
		Prices:      prices,
		Rates:       ratelimit.New(),
	})
	if err != nil {
		panic(fmt.Sprintf("metering: NewInMemoryDev: %v", err))
	}

	return &Dev{
		Meter:    m,
		Keys:     keys,
		Accounts: accounts,
		Balances: balances,
		Recorder: recorder,
		Spending: spendStore,
		Creds:    creds,
		Prices:   prices,
	}
}

// SeedBillingRoot creates a billing-terminus account with the given provider,
// spending floor (µUSD; 0 = prepaid), and initial prepaid balance (µUSD). Children
// that inherit this terminus debit its balance.
func (d *Dev) SeedBillingRoot(ctx context.Context, accountID, provider string, floorMicro, initialBalanceMicro int64) error {
	p := provider
	f := floorMicro
	if err := d.Accounts.Create(ctx, tenant.AccountRecord{
		AccountID:       accountID,
		BillingProvider: &p,
		SpendingFloor:   &f,
	}); err != nil {
		return fmt.Errorf("metering: seed billing root: %w", err)
	}
	if err := d.Balances.InitBalance(ctx, accountID, initialBalanceMicro); err != nil {
		return fmt.Errorf("metering: seed billing root balance: %w", err)
	}
	return nil
}

// SeedChild creates a child account that inherits its billing terminus up the tree
// (nil BillingProvider). The child has no balance of its own; its spend debits the
// nearest ancestor terminus.
func (d *Dev) SeedChild(ctx context.Context, accountID, parentAccountID string) error {
	if err := d.Accounts.Create(ctx, tenant.AccountRecord{
		AccountID:       accountID,
		ParentAccountID: parentAccountID,
	}); err != nil {
		return fmt.Errorf("metering: seed child: %w", err)
	}
	return nil
}

// MintKey stores an API key resolving to the given account. rawToken must be a valid
// key format ("<name>-sk-" + 32 hex) or the resolver rejects it.
// dailyBudget/monthlyBudget are whole-USD spend caps (0 = unlimited). Optional MintOptions
// (e.g. WithRateLimit) configure per-key RPM/TPM rate caps; omitted, the key is rate-unlimited.
func (d *Dev) MintKey(ctx context.Context, rawToken, accountID, parentAccountID string, role Role, dailyBudget, monthlyBudget int, opts ...MintOption) error {
	var o MintOptions
	for _, opt := range opts {
		opt(&o)
	}
	if err := d.Keys.Create(ctx, identity.KeyRecord{
		TokenHash:       identity.HashToken(rawToken),
		AccountID:       accountID,
		ParentAccountID: parentAccountID,
		Role:            role,
		DailyBudget:     dailyBudget,
		MonthlyBudget:   monthlyBudget,
		RPM:             o.RPM,
		TPM:             o.TPM,
	}); err != nil {
		return fmt.Errorf("metering: mint key: %w", err)
	}
	return nil
}

// ListKeys returns every key (revoked included) resolving to accountID — the read a
// key-management surface joins its own display metadata onto. Never returns a raw token.
func (d *Dev) ListKeys(ctx context.Context, accountID string) ([]KeyInfo, error) {
	recs, err := d.Keys.ListByAccount(ctx, accountID)
	if err != nil {
		return nil, fmt.Errorf("metering: list keys: %w", err)
	}
	return toKeyInfos(recs), nil
}

// RevokeKey marks the key with the given token hash revoked (one-way disable). ErrNotFound
// (mapped) if no such key exists.
func (d *Dev) RevokeKey(ctx context.Context, tokenHash string) error {
	if err := d.Keys.Revoke(ctx, tokenHash); err != nil {
		if errors.Is(err, identity.ErrKeyNotFound) {
			return mErr(ErrNotFound, err)
		}
		return fmt.Errorf("metering: revoke key: %w", err)
	}
	return nil
}

// DeleteKey HARD-removes the key with the given token hash (distinct from RevokeKey's soft
// disable) — it disappears from ListKeys. ErrNotFound (mapped) if absent.
func (d *Dev) DeleteKey(ctx context.Context, tokenHash string) error {
	if err := d.Keys.Delete(ctx, tokenHash); err != nil {
		if errors.Is(err, identity.ErrKeyNotFound) {
			return mErr(ErrNotFound, err)
		}
		return fmt.Errorf("metering: delete key: %w", err)
	}
	return nil
}

// SetPrice registers a model's per-MTok rates.
func (d *Dev) SetPrice(modelID string, p Price) { d.Prices.Set(modelID, p) }

// SetOperatorCredential registers the operator-root secret for a vendor.
func (d *Dev) SetOperatorCredential(vendor, secret string) { d.Creds.SetOperator(vendor, secret) }

// RegisterBYO scopes a BYO provider secret to a tenant node (opt-in custody).
func (d *Dev) RegisterBYO(accountID, vendor, secret string) {
	d.Creds.RegisterBYO(accountID, vendor, secret)
}

// BYOVendors lists the vendor names a tenant node has a DIRECTLY registered BYO
// credential for (names only — no secret read path; C-19).
func (d *Dev) BYOVendors(accountID string) []string {
	return d.Creds.BYOVendors(accountID)
}

// Credit deposits amountMicro µUSD into a billing account's balance (top-up), under
// the ledger's ETag CAS. Retries on a concurrent-modification race. reference is the
// opaque idempotency key (a repeated non-empty reference is a no-op; empty = every call
// applies) — the same contract as Runtime.Credit.
func (d *Dev) Credit(ctx context.Context, billingAccountID string, amountMicro int64, reference string) error {
	return creditBalance(ctx, d.Balances, billingAccountID, amountMicro, reference)
}

// Debit withdraws amountMicro µUSD from a billing account's balance (money-out), floored
// at zero (ErrInsufficient on over-balance) and reference-idempotent — the inverse of
// Credit, the same contract as Runtime.Debit.
func (d *Dev) Debit(ctx context.Context, billingAccountID string, amountMicro int64, reference string) error {
	return debitBalance(ctx, d.Balances, billingAccountID, amountMicro, reference)
}

// BalanceOf reads a billing account's current balance straight from the ledger by
// account id (no tenant resolution) — the read counterpart to Credit/Debit. Returns
// ErrNotFound when the account has no balance record.
func (d *Dev) BalanceOf(ctx context.Context, billingAccountID string) (Balance, error) {
	return balanceOf(ctx, d.Balances, billingAccountID)
}

// RecordedEvents returns all usage events recorded through this Dev's meter store.
func (d *Dev) RecordedEvents() []usage.UsageEvent { return d.Recorder.Events() }
