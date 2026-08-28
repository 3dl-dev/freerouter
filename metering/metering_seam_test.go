package metering_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/3dl-dev/freerouter/metering"
)

// validKey is a well-formed API key ("acme-sk-" + 32 hex chars).
const validKey = "acme-sk-0123456789abcdef0123456789abcdef"

// seam is the subset of methods the seam test drives — this mirrors freerouter's
// frmeter.Meter interface so the port proves the library satisfies the seam directly.
type seam interface {
	Resolve(ctx context.Context, bearer string) (metering.TenantRef, error)
	EstimateMicro(ctx context.Context, t metering.TenantRef, modelID string, inputTokenEstimate int) (int64, error)
	Reserve(ctx context.Context, t metering.TenantRef, estCostMicro int64) (metering.Reservation, error)
	Settle(ctx context.Context, r metering.Reservation, u metering.Usage) (metering.SettledUsage, error)
	Release(ctx context.Context, r metering.Reservation) error
	Credential(ctx context.Context, t metering.TenantRef, vendor string) (metering.Credential, error)
	Balance(ctx context.Context, t metering.TenantRef) (metering.Balance, error)
	Generation(ctx context.Context, t metering.TenantRef, generationID string) (metering.GenerationRecord, error)
	Usage(ctx context.Context, t metering.TenantRef, limit int) ([]metering.GenerationRecord, error)
}

// compile-time proof the library's *Meter satisfies the freerouter seam shape.
var _ seam = (*metering.Meter)(nil)

// bootNestedMeter boots the metering core IN-PROCESS over in-memory stores and
// returns it as the seam interface. Tenant tree (2 deep): op-root (billing terminus,
// prepaid $initialMicro) → team-a → dev-1. dev-1 holds validKey; its spend debits
// op-root's nested sub-wallet.
func bootNestedMeter(t *testing.T, initialMicro int64) (seam, *metering.Dev) {
	t.Helper()
	ctx := context.Background()
	d := metering.NewInMemoryDev()
	if err := d.SeedBillingRoot(ctx, "op-root", "sandbox", 0, initialMicro); err != nil {
		t.Fatalf("seed root: %v", err)
	}
	if err := d.SeedChild(ctx, "team-a", "op-root"); err != nil {
		t.Fatalf("seed team-a: %v", err)
	}
	if err := d.SeedChild(ctx, "dev-1", "team-a"); err != nil {
		t.Fatalf("seed dev-1: %v", err)
	}
	if err := d.MintKey(ctx, validKey, "dev-1", "team-a", metering.RoleTenant, 0, 0); err != nil {
		t.Fatalf("mint key: %v", err)
	}
	d.SetPrice("gpt-x", metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0})
	d.SetOperatorCredential("openai", "sk-operator-secret")

	var m seam = d.Meter
	return m, d
}

func terminusBalance(t *testing.T, ctx context.Context, d *metering.Dev) int64 {
	t.Helper()
	rec, err := d.Balances.GetBalance(ctx, "op-root")
	if err != nil {
		t.Fatalf("get terminus balance: %v", err)
	}
	return rec.BalanceMicro
}

// TestInProcessReserveSettleRecordReadBack — a nested-tenant chat metered end-to-end
// through the seam IN-PROCESS: reserve→settle→record→read-back, tokens/cost matching,
// the nested sub-wallet debiting, and the usage event read back via Generation/Balance.
func TestInProcessReserveSettleRecordReadBack(t *testing.T) {
	ctx := context.Background()
	const startMicro = 5_000_000 // $5.00
	m, d := bootNestedMeter(t, startMicro)

	tenant, err := m.Resolve(ctx, validKey)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if tenant.AccountID() != "dev-1" || tenant.ParentAccountID() != "team-a" {
		t.Fatalf("resolved node = %s/%s, want dev-1/team-a", tenant.AccountID(), tenant.ParentAccountID())
	}

	est, err := m.EstimateMicro(ctx, tenant, "gpt-x", 1000)
	if err != nil {
		t.Fatalf("EstimateMicro: %v", err)
	}
	if est <= 0 {
		t.Fatalf("estimate = %d, want > 0", est)
	}
	res, err := m.Reserve(ctx, tenant, est)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if bal := terminusBalance(t, ctx, d); bal != startMicro-est {
		t.Fatalf("balance after Reserve = %d, want %d (pre-decrement of estimate)", bal, startMicro-est)
	}

	cred, err := m.Credential(ctx, tenant, "openai")
	if err != nil {
		t.Fatalf("Credential: %v", err)
	}
	if cred.Secret != "sk-operator-secret" || cred.IsBYOK {
		t.Fatalf("Credential = %+v, want operator secret, is_byok=false", cred)
	}

	u := metering.Usage{InputTokens: 1000, OutputTokens: 500, ModelID: "gpt-x", Vendor: "openai"}
	settled, err := m.Settle(ctx, res, u)
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}

	wantCostMicro := int64(metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0}.CostUSD(1000, 500, 0, 0) * 1_000_000)
	if settled.CostMicro != wantCostMicro {
		t.Fatalf("settled cost = %d µUSD, want %d", settled.CostMicro, wantCostMicro)
	}

	if bal := terminusBalance(t, ctx, d); bal != startMicro-wantCostMicro {
		t.Fatalf("balance after Settle = %d, want %d", bal, startMicro-wantCostMicro)
	}

	gen, err := m.Generation(ctx, tenant, settled.GenerationID)
	if err != nil {
		t.Fatalf("Generation: %v", err)
	}
	if gen.InputTokens != 1000 || gen.OutputTokens != 500 {
		t.Fatalf("Generation tokens = %d/%d, want 1000/500", gen.InputTokens, gen.OutputTokens)
	}
	if gen.CostUSD != settled.CostUSD {
		t.Fatalf("Generation cost = %v, want %v (same number as settled)", gen.CostUSD, settled.CostUSD)
	}
	if gen.AccountID != "dev-1" {
		t.Fatalf("Generation account = %q, want dev-1", gen.AccountID)
	}

	got, err := m.Balance(ctx, tenant)
	if err != nil {
		t.Fatalf("Balance: %v", err)
	}
	if got.BillingAccountID != "op-root" || got.BalanceMicro != startMicro-wantCostMicro {
		t.Fatalf("Balance read = %+v, want terminus op-root at %d", got, startMicro-wantCostMicro)
	}

	if n := len(d.Recorder.Events()); n != 1 {
		t.Fatalf("recorded events = %d, want 1", n)
	}
}

// TestNestedSubWalletDepletedReturns402 — Reserve on a depleted nested sub-wallet
// returns the oracle 402 and streams no tokens.
func TestNestedSubWalletDepletedReturns402(t *testing.T) {
	ctx := context.Background()
	m, d := bootNestedMeter(t, 100) // $0.0001 — below any estimate
	tenant, err := m.Resolve(ctx, validKey)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	est, err := m.EstimateMicro(ctx, tenant, "gpt-x", 1000)
	if err != nil {
		t.Fatalf("EstimateMicro: %v", err)
	}
	if _, err := m.Reserve(ctx, tenant, est); !errors.Is(err, metering.ErrInsufficient) {
		t.Fatalf("Reserve err = %v, want ErrInsufficient", err)
	} else if s := metering.HTTPStatus(err); s != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402", s)
	}
	if bal := terminusBalance(t, ctx, d); bal != 100 {
		t.Fatalf("balance after failed Reserve = %d, want 100 (untouched)", bal)
	}
	if n := len(d.Recorder.Events()); n != 0 {
		t.Fatalf("recorded events = %d, want 0 (no tokens metered)", n)
	}
}

// TestUnknownKeyRejectedByLinkedResolver — an unknown key is a 401 from the resolver.
func TestUnknownKeyRejectedByLinkedResolver(t *testing.T) {
	ctx := context.Background()
	m, _ := bootNestedMeter(t, 5_000_000)
	if _, err := m.Resolve(ctx, "acme-sk-ffffffffffffffffffffffffffffffff"); !errors.Is(err, metering.ErrUnauthorized) {
		t.Fatalf("Resolve err = %v, want ErrUnauthorized", err)
	} else if s := metering.HTTPStatus(err); s != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", s)
	}
}

// TestInvalidKeyFormatRejected — a malformed key (bad format) is also a 401.
func TestInvalidKeyFormatRejected(t *testing.T) {
	ctx := context.Background()
	m, _ := bootNestedMeter(t, 5_000_000)
	if _, err := m.Resolve(ctx, "not-a-valid-key"); !errors.Is(err, metering.ErrUnauthorized) {
		t.Fatalf("Resolve err = %v, want ErrUnauthorized", err)
	} else if s := metering.HTTPStatus(err); s != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", s)
	}
}

// TestReleaseRefundsFully — Release on a provider error restores the full hold.
func TestReleaseRefundsFully(t *testing.T) {
	ctx := context.Background()
	const startMicro = 2_000_000
	m, d := bootNestedMeter(t, startMicro)
	tenant, _ := m.Resolve(ctx, validKey)
	est, _ := m.EstimateMicro(ctx, tenant, "gpt-x", 1000)
	res, err := m.Reserve(ctx, tenant, est)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if err := m.Release(ctx, res); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if bal := terminusBalance(t, ctx, d); bal != startMicro {
		t.Fatalf("balance after Release = %d, want %d (full refund)", bal, startMicro)
	}
}

// TestC18StreamDeadlineBelowReservationTTL — the numeric C-18 invariant: the seam's
// 20m stream deadline is strictly below the library's reservation TTL (30m), read live.
func TestC18StreamDeadlineBelowReservationTTL(t *testing.T) {
	ttl := metering.ReservationTTL()
	if ttl <= 0 {
		t.Fatalf("ReservationTTL = %v, want > 0", ttl)
	}
	const streamMaxDuration = 20 * 60 * 1e9 // 20 minutes in nanoseconds
	if int64(ttl) <= int64(streamMaxDuration) {
		t.Fatalf("ReservationTTL %v must be > StreamMaxDuration 20m", ttl)
	}
}
