package metering

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/3dl-dev/freerouter/metering/internal/budget"
	"github.com/3dl-dev/freerouter/metering/internal/identity"
	"github.com/3dl-dev/freerouter/metering/internal/ledger"
	"github.com/3dl-dev/freerouter/metering/internal/ratelimit"
	sqlstore "github.com/3dl-dev/freerouter/metering/internal/store/sql"
	tablestore "github.com/3dl-dev/freerouter/metering/internal/store/table"
	"github.com/3dl-dev/freerouter/metering/internal/tenant"
	"github.com/3dl-dev/freerouter/metering/internal/usage"
)

// Backend selects the durable store implementation the meter seam runs over. The
// caller only names one; in-memory is a test/dev fixture, a real deployment picks a
// durable backend so state survives a restart.
type Backend string

const (
	// BackendMemory wires in-memory stores. A TEST/DEV FIXTURE ONLY — nothing
	// survives process exit. Equivalent to NewInMemoryDev, exposed through the same
	// Runtime surface so tests share one code path with the durable backends.
	BackendMemory Backend = "memory"
	// BackendSQLite wires SQLite stores over a single file at Config.DSN. Durable.
	// (Implemented in the SQLite backend step; Open returns an error until then.)
	BackendSQLite Backend = "sqlite"
	// BackendPostgres wires Postgres stores over Config.DSN (a libpq/pgx URL). Durable.
	// (Implemented in the Postgres backend step; Open returns an error until then.)
	BackendPostgres Backend = "postgres"
	// BackendTableStorage wires Azure Table Storage over Config.DSN. Durable and
	// scale-to-zero. (Implemented in the Table Storage step; Open returns an error
	// until then.)
	BackendTableStorage Backend = "tablestorage"
)

// RecordingMeter is a usage meter that can also list what it recorded, so a host can
// read events back through the same handle it records them on.
type RecordingMeter interface {
	usage.Meter
	Events() []usage.UsageEvent
}

// RuntimeConfig selects a durable backend for Open.
type RuntimeConfig struct {
	// Backend names the store implementation (default BackendMemory if empty).
	Backend Backend
	// DSN is the backend's connection string. Ignored for BackendMemory.
	DSN string
}

// Runtime is a backend-selectable wiring of the meter seam: the *Meter plus the
// interface-typed store set behind it and the operator-config resolvers, with a
// Close for the durable backend. Operator config (credentials, prices) is NOT
// persisted — it is re-seeded at boot from the host's config.
type Runtime struct {
	Meter *Meter

	Keys         identity.KeyStore
	Accounts     tenant.AccountStore
	Balances     ledger.BalanceStore
	Reservations ledger.ReservationStore
	Spending     budget.SpendingStore
	Recorder     RecordingMeter

	Creds  *CredentialResolver
	Prices *StaticPrices

	backend Backend
	closer  io.Closer
}

// Open builds a Runtime over the configured backend. For durable backends it wires
// the store set and recovers reservations a previous process left open
// (LoadReservations) so a crash mid-reserve does not leak a hold. The caller
// re-registers operator credentials + prices afterward.
func Open(cfg RuntimeConfig) (*Runtime, error) {
	if cfg.Backend == "" {
		cfg.Backend = BackendMemory
	}

	var (
		keys         identity.KeyStore
		accounts     tenant.AccountStore
		accChecker   identity.AccountChecker
		balances     ledger.BalanceStore
		reservations ledger.ReservationStore
		spending     budget.SpendingStore
		recorder     RecordingMeter
		closer       io.Closer
	)

	switch cfg.Backend {
	case BackendMemory:
		memAccounts := tenant.NewMemoryAccountStore()
		keys = identity.NewMemoryKeyStore()
		accounts = memAccounts
		accChecker = memAccounts
		balances = ledger.NewMemoryBalanceStore()
		reservations = ledger.NewMemoryReservationStore()
		spending = budget.NewMemorySpendingStore()
		recorder = usage.NewMemoryMeter()

	case BackendSQLite:
		if cfg.DSN == "" {
			return nil, fmt.Errorf("metering: backend %q requires a DSN (SQLite file path)", cfg.Backend)
		}
		st, err := sqlstore.OpenSQLite(cfg.DSN)
		if err != nil {
			return nil, fmt.Errorf("metering: open sqlite: %w", err)
		}
		keys = st.Keys
		accounts = st.Accounts
		accChecker = st.Accounts
		balances = st.Balances
		reservations = st.Reservations
		spending = st.Spending
		recorder = st.Usage
		closer = st

	case BackendPostgres:
		if cfg.DSN == "" {
			return nil, fmt.Errorf("metering: backend %q requires a DSN (Postgres URL)", cfg.Backend)
		}
		st, err := sqlstore.OpenPostgres(cfg.DSN)
		if err != nil {
			return nil, fmt.Errorf("metering: open postgres: %w", err)
		}
		keys = st.Keys
		accounts = st.Accounts
		accChecker = st.Accounts
		balances = st.Balances
		reservations = st.Reservations
		spending = st.Spending
		recorder = st.Usage
		closer = st

	case BackendTableStorage:
		if cfg.DSN == "" {
			return nil, fmt.Errorf("metering: backend %q requires a DSN (Azure Storage connection string)", cfg.Backend)
		}
		st, err := tablestore.Open(cfg.DSN)
		if err != nil {
			return nil, fmt.Errorf("metering: open table storage: %w", err)
		}
		keys = st.Keys
		accounts = st.Accounts
		accChecker = st.Accounts
		balances = st.Balances
		reservations = st.Reservations
		spending = st.Spending
		recorder = st.Usage
		closer = st

	default:
		return nil, fmt.Errorf("metering: unknown backend %q", cfg.Backend)
	}

	balanceLimiter := ledger.NewBalanceLimiterWithStore(balances, accounts, reservations)
	if err := balanceLimiter.LoadReservations(context.Background()); err != nil {
		if closer != nil {
			_ = closer.Close()
		}
		return nil, fmt.Errorf("metering: recover reservations: %w", err)
	}

	creds := NewCredentialResolver(accounts)
	prices := NewStaticPrices()

	m, err := New(Config{
		Resolver:    identity.NewAPIKeyResolver(keys, accChecker),
		Spending:    budget.NewSpendingLimiter(spending),
		Balance:     balanceLimiter,
		Balances:    balances,
		Accounts:    accounts,
		Recorder:    recorder,
		Lister:      recorder,
		Credentials: creds,
		Prices:      prices,
		Rates:       ratelimit.New(),
	})
	if err != nil {
		if closer != nil {
			_ = closer.Close()
		}
		return nil, err
	}

	return &Runtime{
		Meter:        m,
		Keys:         keys,
		Accounts:     accounts,
		Balances:     balances,
		Reservations: reservations,
		Spending:     spending,
		Recorder:     recorder,
		Creds:        creds,
		Prices:       prices,
		backend:      cfg.Backend,
		closer:       closer,
	}, nil
}

// Backend reports which backend this Runtime was opened over.
func (r *Runtime) Backend() Backend { return r.backend }

// Close releases the backend. After Close the Runtime must not be used.
func (r *Runtime) Close() error {
	if r.closer != nil {
		return r.closer.Close()
	}
	return nil
}

// Seam returns the meter seam (the *Meter satisfies the host's Meter interface).
func (r *Runtime) Seam() *Meter { return r.Meter }

// --- seed / provision surface (mirrors Dev) ---

// SeedBillingRoot creates a billing-terminus account with an initial prepaid balance.
func (r *Runtime) SeedBillingRoot(ctx context.Context, accountID, provider string, floorMicro, initialBalanceMicro int64) error {
	p := provider
	f := floorMicro
	if err := r.Accounts.Create(ctx, tenant.AccountRecord{
		AccountID:       accountID,
		BillingProvider: &p,
		SpendingFloor:   &f,
	}); err != nil {
		return fmt.Errorf("metering: seed billing root: %w", err)
	}
	if err := r.Balances.InitBalance(ctx, accountID, initialBalanceMicro); err != nil {
		return fmt.Errorf("metering: seed billing root balance: %w", err)
	}
	return nil
}

// SeedChild creates a child account that inherits its billing terminus up the tree.
func (r *Runtime) SeedChild(ctx context.Context, accountID, parentAccountID string) error {
	if err := r.Accounts.Create(ctx, tenant.AccountRecord{
		AccountID:       accountID,
		ParentAccountID: parentAccountID,
	}); err != nil {
		return fmt.Errorf("metering: seed child: %w", err)
	}
	return nil
}

// MintOptions carries optional per-key configuration for MintKey beyond the required
// identity + budget arguments. A zero-valued field leaves the key at library defaults
// (unlimited). It carries no product vocabulary — plain per-key rate ints.
type MintOptions struct {
	// RPM / TPM are the key's per-key rate caps (requests/tokens per minute; 0 = unlimited),
	// enforced by the pre-flight rate gate (parity epic #10).
	RPM int
	TPM int
}

// MintOption mutates MintOptions.
type MintOption func(*MintOptions)

// WithRateLimit sets the minted key's per-key RPM/TPM rate caps (0 = unlimited on that axis).
func WithRateLimit(rpm, tpm int) MintOption {
	return func(o *MintOptions) { o.RPM, o.TPM = rpm, tpm }
}

// MintKey stores an API key resolving to the given account. Optional MintOptions (e.g.
// WithRateLimit) configure per-key rate caps; omitted, the key is rate-unlimited.
func (r *Runtime) MintKey(ctx context.Context, rawToken, accountID, parentAccountID string, role Role, dailyBudget, monthlyBudget int, opts ...MintOption) error {
	var o MintOptions
	for _, opt := range opts {
		opt(&o)
	}
	if err := r.Keys.Create(ctx, identity.KeyRecord{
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

// KeyInfo is the public, product-neutral view of a stored API key: identity + per-key
// budget + revocation posture, NEVER the raw token (only its hash). It is what a management
// surface lists; it carries no product vocabulary, so the library stays extraction-clean.
type KeyInfo struct {
	TokenHash       string
	AccountID       string
	ParentAccountID string
	Role            Role
	DailyBudget     int
	MonthlyBudget   int
	RPM             int
	TPM             int
	Revoked         bool
	CreatedAt       time.Time
	RevokedAt       *time.Time
}

// ListKeys returns every key (revoked included) that resolves to accountID — the read a
// key-management surface joins its own display metadata onto. Never returns a raw token.
func (r *Runtime) ListKeys(ctx context.Context, accountID string) ([]KeyInfo, error) {
	recs, err := r.Keys.ListByAccount(ctx, accountID)
	if err != nil {
		return nil, fmt.Errorf("metering: list keys: %w", err)
	}
	return toKeyInfos(recs), nil
}

// RevokeKey marks the key with the given token hash revoked (one-way disable): a subsequent
// Resolve of the bearer is rejected. ErrNotFound (mapped) if no such key exists.
func (r *Runtime) RevokeKey(ctx context.Context, tokenHash string) error {
	if err := r.Keys.Revoke(ctx, tokenHash); err != nil {
		if errors.Is(err, identity.ErrKeyNotFound) {
			return mErr(ErrNotFound, err)
		}
		return fmt.Errorf("metering: revoke key: %w", err)
	}
	return nil
}

// HashToken returns the SHA-256 hex digest a raw bearer token is stored under — the stable,
// NON-SECRET key id a management surface addresses a key by (list/revoke). It never exposes
// the raw token; the digest is one-way and cannot authenticate.
func HashToken(token string) string { return identity.HashToken(token) }

// DeleteKey HARD-removes the key with the given token hash — it disappears from ListKeys and can
// never authenticate again (distinct from RevokeKey's soft disable). ErrNotFound (mapped) if absent.
func (r *Runtime) DeleteKey(ctx context.Context, tokenHash string) error {
	if err := r.Keys.Delete(ctx, tokenHash); err != nil {
		if errors.Is(err, identity.ErrKeyNotFound) {
			return mErr(ErrNotFound, err)
		}
		return fmt.Errorf("metering: delete key: %w", err)
	}
	return nil
}

// toKeyInfos maps internal key records to the public KeyInfo view (no raw token exposure).
func toKeyInfos(recs []identity.KeyRecord) []KeyInfo {
	out := make([]KeyInfo, 0, len(recs))
	for _, rec := range recs {
		out = append(out, KeyInfo{
			TokenHash:       rec.TokenHash,
			AccountID:       rec.AccountID,
			ParentAccountID: rec.ParentAccountID,
			Role:            rec.Role,
			DailyBudget:     rec.DailyBudget,
			MonthlyBudget:   rec.MonthlyBudget,
			RPM:             rec.RPM,
			TPM:             rec.TPM,
			Revoked:         rec.Revoked,
			CreatedAt:       rec.CreatedAt,
			RevokedAt:       rec.RevokedAt,
		})
	}
	return out
}

// Credit deposits amountMicro µUSD into a billing account's balance (money-in), under
// the ledger's ETag CAS — the same store the meter debits at settle. Retries on a
// concurrent-modification race.
//
// reference is an opaque, domain-neutral idempotency key: a repeated NON-EMPTY reference
// is an atomic no-op (exactly-once money-in, e.g. a redelivered payment webhook), the
// guard held inside the same CAS transaction as the balance mutation. An EMPTY reference
// is non-idempotent — every call applies (back-compat for internal callers that do not
// dedupe, such as test top-up and provider accrual).
func (r *Runtime) Credit(ctx context.Context, billingAccountID string, amountMicro int64, reference string) error {
	return creditBalance(ctx, r.Balances, billingAccountID, amountMicro, reference)
}

// Debit withdraws amountMicro µUSD from a billing account's balance (money-out) — the
// inverse of Credit and the ledger leg of a payout. It runs the same ETag-CAS retry loop
// and REFUSES to drive the balance below zero (the never-negative invariant lives in the
// store): an over-balance debit returns ErrInsufficient and leaves the balance unchanged,
// so a payout can never exceed the accrued balance. reference is the same opaque
// idempotency key as Credit — a repeated NON-EMPTY reference is an atomic no-op (a
// retried payout withdraws once); an EMPTY reference is non-idempotent.
func (r *Runtime) Debit(ctx context.Context, billingAccountID string, amountMicro int64, reference string) error {
	return debitBalance(ctx, r.Balances, billingAccountID, amountMicro, reference)
}

// BalanceOf reads a billing account's current balance straight from the ledger by
// account id (no tenant resolution) — the read counterpart to Credit/Debit for callers
// that hold an account id rather than a bearer/TenantRef (a payment webhook, a payout).
// Returns ErrNotFound when the account has no balance record.
func (r *Runtime) BalanceOf(ctx context.Context, billingAccountID string) (Balance, error) {
	return balanceOf(ctx, r.Balances, billingAccountID)
}

// SetPrice registers a model's per-MTok rates (operator config, re-seeded at boot).
func (r *Runtime) SetPrice(modelID string, p Price) { r.Prices.Set(modelID, p) }

// SetOperatorCredential registers the operator-root secret for a vendor.
func (r *Runtime) SetOperatorCredential(vendor, secret string) { r.Creds.SetOperator(vendor, secret) }

// RegisterBYO scopes a BYO provider secret to a tenant node (opt-in custody).
func (r *Runtime) RegisterBYO(accountID, vendor, secret string) {
	r.Creds.RegisterBYO(accountID, vendor, secret)
}

// BYOVendors lists the vendor names a tenant node has a DIRECTLY registered BYO
// credential for (names only — there is no secret read path; the resolver never
// returns a stored BYO secret).
func (r *Runtime) BYOVendors(accountID string) []string {
	return r.Creds.BYOVendors(accountID)
}

// RecordedEvents returns all usage events recorded through this Runtime's meter store.
func (r *Runtime) RecordedEvents() []usage.UsageEvent { return r.Recorder.Events() }

// balanceOf reads a billing account's balance from the ledger store and shapes it as a
// public Balance. The single read primitive behind Runtime.BalanceOf and Dev.BalanceOf.
func balanceOf(ctx context.Context, balances ledger.BalanceStore, billingAccountID string) (Balance, error) {
	rec, err := balances.GetBalance(ctx, billingAccountID)
	if err != nil {
		if errors.Is(err, ledger.ErrBalanceNotFound) {
			return Balance{}, mErr(ErrNotFound, err)
		}
		return Balance{}, fmt.Errorf("metering: balance of %q: %w", billingAccountID, err)
	}
	return Balance{BillingAccountID: billingAccountID, BalanceMicro: rec.BalanceMicro}, nil
}

// creditBalance is the single deposit primitive behind both Dev.Credit and
// Runtime.Credit: read → AddBalanceRef under ETag CAS, retrying the concurrent-write
// race. The reference is recorded atomically with the balance mutation by the store, so
// a duplicate reference is a clean no-op even under a crash/redelivery.
func creditBalance(ctx context.Context, balances ledger.BalanceStore, billingAccountID string, amountMicro int64, reference string) error {
	if amountMicro <= 0 {
		return fmt.Errorf("metering: credit amount must be positive, got %d", amountMicro)
	}
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		rec, err := balances.GetBalance(ctx, billingAccountID)
		if err != nil {
			return fmt.Errorf("metering: credit: read balance: %w", err)
		}
		// applied=false with no error is a duplicate-reference no-op (idempotent success).
		if _, _, err := balances.AddBalanceRef(ctx, billingAccountID, amountMicro, reference, rec.ETag); err != nil {
			if errors.Is(err, ledger.ErrETagMismatch) {
				lastErr = err
				continue
			}
			return fmt.Errorf("metering: credit: add balance: %w", err)
		}
		return nil
	}
	return fmt.Errorf("metering: credit: exhausted retries: %w", lastErr)
}

// debitBalance is the single withdrawal primitive behind Runtime.Debit: read →
// SubtractBalanceRef under ETag CAS, retrying the concurrent-write race. The store floors
// the balance at zero (ErrBalanceDepleted, remapped here to the public ErrInsufficient so
// callers outside the library can detect an over-balance payout) and records the
// reference atomically with the mutation, so a duplicate reference is a clean no-op.
func debitBalance(ctx context.Context, balances ledger.BalanceStore, billingAccountID string, amountMicro int64, reference string) error {
	if amountMicro <= 0 {
		return fmt.Errorf("metering: debit amount must be positive, got %d", amountMicro)
	}
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		rec, err := balances.GetBalance(ctx, billingAccountID)
		if err != nil {
			return fmt.Errorf("metering: debit: read balance: %w", err)
		}
		if _, _, err := balances.SubtractBalanceRef(ctx, billingAccountID, amountMicro, reference, rec.ETag); err != nil {
			if errors.Is(err, ledger.ErrETagMismatch) {
				lastErr = err
				continue
			}
			if errors.Is(err, ledger.ErrBalanceDepleted) {
				// Classify as a *MeterError (402) so HTTPStatus maps an over-balance
				// payout the same as Reserve's insufficiency — not a bare sentinel that
				// falls through to 500. errors.Is(…, ErrInsufficient) still holds via
				// MeterError.Unwrap, so callers detecting insufficiency are unaffected.
				return mErr(ErrInsufficient, err)
			}
			return fmt.Errorf("metering: debit: subtract balance: %w", err)
		}
		return nil
	}
	return fmt.Errorf("metering: debit: exhausted retries: %w", lastErr)
}
