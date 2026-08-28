// Package metering is freerouter's in-repo, infinitely-nested metering core — the
// un-bypassable reserve→settle→record money spine, exposed as the single public
// surface the host links. It subsumes the capability freerouter previously linked
// from forge/meterlib, reproducing that surface 1:1 while re-factoring the internals
// as our own generic library (domain-neutral tenant/ledger/budget/usage packages).
//
// It is built to be EXTRACTED as the seed of "forge 2.0 = pure infinitely-nested
// tenant metering": nothing under metering/ imports the freerouter tree — only the
// standard library and (in later steps) storage drivers.
//
// Semantics preserved: nested-tenant resolution to a billing terminus,
// spending-then-balance pre-decrement, refund-overestimate / charge-underestimate at
// settle, a TOCTOU-guarded reservation store (no double-settle), a 30m reservation
// TTL reconciler, ETag-CAS int64 µUSD money, operator/BYO credential resolution at
// egress only, and oracle-mirrored HTTP statuses.
package metering

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/3dl-dev/freerouter/metering/internal/budget"
	"github.com/3dl-dev/freerouter/metering/internal/identity"
	"github.com/3dl-dev/freerouter/metering/internal/ledger"
	"github.com/3dl-dev/freerouter/metering/internal/ratelimit"
	"github.com/3dl-dev/freerouter/metering/internal/tenant"
	"github.com/3dl-dev/freerouter/metering/internal/usage"
)

// Meter is the in-process metering seam. It composes the reserve→settle→record spine
// behind the methods the host's egress path calls. Every method is a function call;
// none is an HTTP request.
type Meter struct {
	resolver identity.IdentityResolver
	spending *budget.SpendingLimiter
	balance  *ledger.BalanceLimiter
	balances ledger.BalanceStore
	accounts tenant.AccountStore
	rec      usage.Meter
	lister   ledger.UsageEventLister
	creds    *CredentialResolver
	prices   PriceSource
	rates    *ratelimit.Limiter
}

// Config carries the library components. All fields are required.
type Config struct {
	Resolver    identity.IdentityResolver
	Spending    *budget.SpendingLimiter
	Balance     *ledger.BalanceLimiter
	Balances    ledger.BalanceStore
	Accounts    tenant.AccountStore
	Recorder    usage.Meter
	Lister      ledger.UsageEventLister
	Credentials *CredentialResolver
	Prices      PriceSource
	// Rates is the per-key RPM/TPM rate limiter (parity epic #10). OPTIONAL: when nil,
	// New installs a fresh in-memory limiter, so every key defaults to unlimited unless
	// its KeyRecord carries an RPM/TPM cap. Rate state is in-memory and restart-resets.
	Rates *ratelimit.Limiter
}

// New builds a Meter from the library components. Returns an error if any dependency
// is nil.
func New(cfg Config) (*Meter, error) {
	switch {
	case cfg.Resolver == nil:
		return nil, errors.New("metering: Config.Resolver is required")
	case cfg.Spending == nil:
		return nil, errors.New("metering: Config.Spending is required")
	case cfg.Balance == nil:
		return nil, errors.New("metering: Config.Balance is required")
	case cfg.Balances == nil:
		return nil, errors.New("metering: Config.Balances is required")
	case cfg.Accounts == nil:
		return nil, errors.New("metering: Config.Accounts is required")
	case cfg.Recorder == nil:
		return nil, errors.New("metering: Config.Recorder is required")
	case cfg.Lister == nil:
		return nil, errors.New("metering: Config.Lister is required")
	case cfg.Credentials == nil:
		return nil, errors.New("metering: Config.Credentials is required")
	case cfg.Prices == nil:
		return nil, errors.New("metering: Config.Prices is required")
	}
	rates := cfg.Rates
	if rates == nil {
		rates = ratelimit.New()
	}
	return &Meter{
		resolver: cfg.Resolver,
		spending: cfg.Spending,
		balance:  cfg.Balance,
		balances: cfg.Balances,
		accounts: cfg.Accounts,
		rec:      cfg.Recorder,
		lister:   cfg.Lister,
		creds:    cfg.Credentials,
		prices:   cfg.Prices,
		rates:    rates,
	}, nil
}

// ReservationTTL exposes the library's DefaultReservationTTL so the host can assert
// its stream deadline stays strictly below it (C-18). Read live, never copied.
func ReservationTTL() time.Duration { return ledger.DefaultReservationTTL }

// Resolve maps an opaque bearer token to a tenant node, or ErrUnauthorized (401).
func (m *Meter) Resolve(ctx context.Context, bearer string) (TenantRef, error) {
	rec, err := m.resolver.Resolve(ctx, bearer)
	if err != nil {
		return TenantRef{}, mErr(ErrUnauthorized, err)
	}
	return TenantRef{rec: rec}, nil
}

// priceKeySep joins a served endpoint's vendor and model id into the composite
// pricing key the meter looks up. The host's PriceSource is keyed on this same
// "vendor|modelID" composite (freerouter's catalog Endpoint.Key uses the identical
// separator). It is a plain string join, deliberately NOT a host type — the key is
// opaque to PriceSource, so the library stays extraction-clean (no vendor/endpoint
// concept enters as a type).
const priceKeySep = "|"

// lookupPrice resolves the price for the ACTUALLY-served endpoint. It prefers the
// composite "vendor|modelID" key, so the same model id served by two endpoints
// settles at each endpoint's OWN price. It falls back to the bare model id when the
// composite is not registered — i.e. a caller with no served vendor yet (the pre-call
// estimate) or a single-endpoint / back-compat deployment whose source is keyed on
// bare model ids. ok is false only when neither key resolves.
func (m *Meter) lookupPrice(vendor, modelID string) (Price, bool) {
	if vendor != "" {
		if p, ok := m.prices.Price(vendor + priceKeySep + modelID); ok {
			return p, true
		}
	}
	return m.prices.Price(modelID)
}

// EstimateMicro converts a pre-call token estimate to a reservation amount using the
// linked pricing. It prices the input plus an equal output allowance so the
// reservation over-covers and Settle refunds the difference. The served endpoint is
// not known yet at estimate time, so it prices by the bare model id (the composite-key
// fallback); the reservation over-covers and Settle trues up to the served endpoint.
func (m *Meter) EstimateMicro(_ context.Context, _ TenantRef, modelID string, inputTokenEstimate int) (int64, error) {
	p, ok := m.lookupPrice("", modelID)
	if !ok {
		return 0, mErr(ErrNotFound, fmt.Errorf("no price for model %q", modelID))
	}
	est := p.CostUSD(inputTokenEstimate, inputTokenEstimate, 0, 0)
	return budget.USDToMicro(est), nil
}

// Reserve gates the request: budget cap (SpendingLimiter) then nested sub-wallet
// balance (BalanceLimiter, which resolves the billing terminus up the tree). Both
// pre-decrement before any provider stream. A depleted budget or sub-wallet returns
// ErrInsufficient (402). On the balance failure the already-held budget reservation
// is refunded so no hold leaks.
func (m *Meter) Reserve(ctx context.Context, t TenantRef, estMicro int64) (Reservation, error) {
	// PRE-FLIGHT RATE GATE (parity epic #10): enforce the key's per-key RPM/TPM window
	// BEFORE any spending/balance pre-decrement. A rate-limited request returns ErrRateLimited
	// (429) here and never reserves, never egresses, and never touches the ledger — so the
	// reserve/settle/release invariants are undisturbed (a rate-limited request does nothing).
	// Unlimited (no RPM/TPM configured) is a zero-overhead pass.
	if dec := m.rates.Admit(t.rec.TokenHash, ratelimit.Limit{RPM: t.rec.RPM, TPM: t.rec.TPM}); !dec.Allowed {
		return Reservation{}, rateLimitErr(dec)
	}

	spendResID, err := m.spending.PreDecrement(ctx, t.rec, budget.MicroToUSD(estMicro))
	if err != nil {
		if errors.Is(err, budget.ErrBudgetExceeded) {
			return Reservation{}, mErr(ErrInsufficient, err)
		}
		return Reservation{}, mErr(err, nil)
	}

	balResID, err := m.balance.PreDecrement(ctx, t.rec.AccountID, estMicro)
	if err != nil {
		_ = m.spending.Refund(ctx, spendResID)
		if errors.Is(err, ledger.ErrBalanceDepleted) {
			return Reservation{}, mErr(ErrInsufficient, err)
		}
		return Reservation{}, mErr(err, nil)
	}

	genID, err := newGenerationID()
	if err != nil {
		_ = m.spending.Refund(ctx, spendResID)
		_ = m.balance.Refund(ctx, balResID)
		return Reservation{}, mErr(err, nil)
	}

	return Reservation{
		tenant:           t,
		spendResID:       spendResID,
		balanceResID:     balResID,
		billingAccountID: m.balance.BillingAccountID(balResID),
		estMicro:         estMicro,
		generationID:     genID,
	}, nil
}

// Settle finalizes with the actual metered cost: computes the authoritative cost,
// adjusts both holds (refund overestimate / charge underestimate), records a usage
// event, and returns the settled cost + is_byok. An unpriceable model refunds BOTH
// holds so nothing leaks, then fails with ErrNotFound.
func (m *Meter) Settle(ctx context.Context, r Reservation, u Usage) (SettledUsage, error) {
	// Price by the ACTUALLY-served endpoint (u.Vendor|u.ModelID), falling back to the
	// bare model id — so multi-endpoint routing settles the real served cost.
	p, ok := m.lookupPrice(u.Vendor, u.ModelID)
	if !ok {
		_ = m.spending.Refund(ctx, r.spendResID)
		_ = m.balance.Refund(ctx, r.balanceResID)
		return SettledUsage{}, mErr(ErrNotFound, fmt.Errorf("no price for model %q", u.ModelID))
	}
	costUSD := p.CostUSD(u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens)
	costMicro := budget.USDToMicro(costUSD)

	_ = m.spending.Adjust(ctx, r.spendResID, costUSD)
	adjustErr := m.balance.Adjust(ctx, r.balanceResID, costMicro)

	isBYOK := false
	if cred, err := m.creds.resolve(ctx, r.tenant, u.Vendor); err == nil {
		isBYOK = cred.IsBYOK
	}

	event := usage.UsageEvent{
		AccountID:        r.tenant.rec.AccountID,
		BillingAccountID: r.billingAccountID,
		KeyHashPrefix:    safePrefix(r.tenant.rec.TokenHash, 8),
		ModelID:          u.ModelID,
		Provider:         u.Vendor,
		Status:           usage.StatusOK,
		InputTokens:      u.InputTokens,
		OutputTokens:     u.OutputTokens,
		CacheReadTokens:  u.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens,
		CostUSD:          costUSD,
		TokenCountMethod: usage.TokenCountActual,
		ServiceID:        "freerouter",
		Timestamp:        time.Now().UTC(),
		GenerationID:     r.generationID,
	}
	if adjustErr != nil {
		event.AdjustStatus = "failed"
		event.AdjustError = adjustErr.Error()
	} else if r.billingAccountID != "" {
		event.AdjustStatus = "ok"
	}
	_ = m.rec.RecordUsage(ctx, event)

	// TPM accounting (parity epic #10): record the actually-consumed tokens into the key's
	// rolling rate window, ONLY when the key opted into a TPM cap. This is a pure, in-memory
	// non-billing side effect AFTER the ledger work — it neither fails nor perturbs the
	// settle/refund path (the reserve/settle/release invariants are untouched).
	if r.tenant.rec.TPM > 0 {
		m.rates.RecordTokens(r.tenant.rec.TokenHash,
			u.InputTokens+u.OutputTokens+u.CacheReadTokens+u.CacheWriteTokens)
	}

	return SettledUsage{
		CostUSD:      costUSD,
		CostMicro:    costMicro,
		IsBYOK:       isBYOK,
		GenerationID: r.generationID,
		InputTokens:  u.InputTokens,
		OutputTokens: u.OutputTokens,
	}, nil
}

// Release fully refunds an open reservation (provider error, zero tokens delivered).
func (m *Meter) Release(ctx context.Context, r Reservation) error {
	_ = m.spending.Refund(ctx, r.spendResID)
	_ = m.balance.Refund(ctx, r.balanceResID)
	return nil
}

// Credential resolves the provider secret for this tenant+vendor, walking the tree
// (operator-root default, BYO override). The secret materializes only here, at egress.
func (m *Meter) Credential(ctx context.Context, t TenantRef, vendor string) (Credential, error) {
	return m.creds.resolve(ctx, t, vendor)
}

// Balance returns the tenant's nested sub-wallet balance, read from the balance store
// on the resolved billing terminus.
func (m *Meter) Balance(ctx context.Context, t TenantRef) (Balance, error) {
	terminus, err := m.accounts.ResolveBillingAccount(ctx, t.rec.AccountID)
	if err != nil {
		return Balance{}, mErr(ErrNotFound, err)
	}
	rec, err := m.balances.GetBalance(ctx, terminus.AccountID)
	if err != nil {
		if errors.Is(err, ledger.ErrBalanceNotFound) {
			return Balance{}, mErr(ErrNotFound, err)
		}
		return Balance{}, mErr(err, nil)
	}
	return Balance{
		BillingAccountID: terminus.AccountID,
		BalanceMicro:     rec.BalanceMicro,
		Pools:            rec.Pools,
	}, nil
}

// Generation returns per-request cost/tokens for one completion, scoped to the
// tenant's own account — a tenant cannot read another account's generation.
func (m *Meter) Generation(_ context.Context, t TenantRef, generationID string) (GenerationRecord, error) {
	q := ledger.NewUsageQuery(m.lister)
	for _, e := range q.ByGenerationID(generationID) {
		if e.AccountID != t.rec.AccountID {
			continue
		}
		return GenerationRecord{
			GenerationID: e.GenerationID,
			AccountID:    e.AccountID,
			ModelID:      e.ModelID,
			Provider:     e.Provider,
			CostUSD:      e.CostUSD,
			InputTokens:  e.InputTokens,
			OutputTokens: e.OutputTokens,
			Timestamp:    e.Timestamp,
		}, nil
	}
	return GenerationRecord{}, mErr(ErrNotFound, fmt.Errorf("generation %q", generationID))
}

// UsageListDefaultLimit / UsageListMaxLimit bound the activity-feed page size. A
// non-positive or oversized limit is clamped to the default.
const (
	UsageListDefaultLimit = 50
	UsageListMaxLimit     = 200
)

// Usage lists the tenant's recent generations, newest first, capped at limit —
// scoped to the tenant's OWN account, returning only real completions (events
// carrying a GenerationID).
func (m *Meter) Usage(_ context.Context, t TenantRef, limit int) ([]GenerationRecord, error) {
	if limit <= 0 || limit > UsageListMaxLimit {
		limit = UsageListDefaultLimit
	}
	q := ledger.NewUsageQuery(m.lister)
	events := q.ByAccount(t.rec.AccountID)
	sort.SliceStable(events, func(i, j int) bool {
		return events[i].Timestamp.After(events[j].Timestamp)
	})
	out := make([]GenerationRecord, 0, limit)
	for _, e := range events {
		if e.GenerationID == "" {
			continue
		}
		if len(out) >= limit {
			break
		}
		out = append(out, GenerationRecord{
			GenerationID: e.GenerationID,
			AccountID:    e.AccountID,
			ModelID:      e.ModelID,
			Provider:     e.Provider,
			CostUSD:      e.CostUSD,
			InputTokens:  e.InputTokens,
			OutputTokens: e.OutputTokens,
			Timestamp:    e.Timestamp,
		})
	}
	return out, nil
}

// rateLimitErr wraps a rejected rate-limit Decision as a 429 MeterError carrying the
// header snapshot the host relays (X-RateLimit-* + Retry-After).
func rateLimitErr(dec ratelimit.Decision) *MeterError {
	me := mErr(ErrRateLimited, nil)
	me.Rate = &RateLimitSnapshot{
		Limit:      dec.Limit,
		Remaining:  dec.Remaining,
		Reset:      dec.Reset,
		RetryAfter: dec.RetryAfter,
	}
	return me
}

func newGenerationID() (string, error) {
	b := make([]byte, 16)
	if _, err := cryptorand.Read(b); err != nil {
		return "", err
	}
	return "gen-" + hex.EncodeToString(b), nil
}

func safePrefix(s string, n int) string {
	if len(s) < n {
		return s
	}
	return s[:n]
}
