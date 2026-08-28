package meter_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// validKey is a well-formed freerouter API key (fr-sk- + 32 hex chars).
const validKey = "fr-sk-0123456789abcdef0123456789abcdef"

// bootNestedMeter boots the in-repo metering core IN-PROCESS over in-memory stores —
// no external service, nothing mocked at the meter boundary — and returns it AS
// freerouter's seam interface (frmeter.Meter). The returned interface is backed by
// *metering.Meter, the in-repo metering package: this is the pivot keystone proof that
// the meter is the in-repo metering library, not an external service.
//
// Tenant tree (2 deep): op-root (billing terminus, prepaid $5) → team-a → dev-1.
// dev-1 holds validKey; its spend debits op-root's nested sub-wallet.
func bootNestedMeter(t *testing.T, initialMicro int64) (frmeter.Meter, *metering.Dev) {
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

	// The in-repo meter, held through freerouter's seam interface.
	var m frmeter.Meter = d.Meter
	return m, d
}

// TestInProcessReserveSettleRecordReadBack is the DoD: a real nested-tenant chat is
// metered end-to-end through the seam IN-PROCESS — reserve→settle→record→read-back —
// with tokens/cost matching, the nested sub-wallet debiting in the linked store, and
// the usage event read back via Generation/Balance. no external service is started.
func TestInProcessReserveSettleRecordReadBack(t *testing.T) {
	ctx := context.Background()
	const startMicro = 5_000_000 // $5.00
	m, d := bootNestedMeter(t, startMicro)

	// (2) Resolve the opaque bearer to a nested tenant node.
	tenant, err := m.Resolve(ctx, validKey)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if tenant.AccountID() != "dev-1" || tenant.ParentAccountID() != "team-a" {
		t.Fatalf("resolved node = %s/%s, want dev-1/team-a", tenant.AccountID(), tenant.ParentAccountID())
	}

	// (3) Reserve against the nested sub-wallet before any provider stream.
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

	// (4) Credential materializes only here, at egress — operator-root for 0.1.
	cred, err := m.Credential(ctx, tenant, "openai")
	if err != nil {
		t.Fatalf("Credential: %v", err)
	}
	if cred.Secret != "sk-operator-secret" || cred.IsBYOK {
		t.Fatalf("Credential = %+v, want operator secret, is_byok=false", cred)
	}

	// (7) Settle the actual metered usage: debit the delta + record the event.
	u := metering.Usage{InputTokens: 1000, OutputTokens: 500, ModelID: "gpt-x", Vendor: "openai"}
	settled, err := m.Settle(ctx, res, u)
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}

	// Authoritative cost = the metering library's formula: 1000*3/1e6 + 500*15/1e6.
	wantCostMicro := int64(metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0}.CostUSD(1000, 500, 0, 0) * 1_000_000)
	if settled.CostMicro != wantCostMicro {
		t.Fatalf("settled cost = %d µUSD, want %d", settled.CostMicro, wantCostMicro)
	}

	// The nested sub-wallet debits to exactly the actual cost (estimate refunded).
	if bal := terminusBalance(t, ctx, d); bal != startMicro-wantCostMicro {
		t.Fatalf("balance after Settle = %d, want %d", bal, startMicro-wantCostMicro)
	}

	// record→read-back: the usage event is in the LINKED meter's store, attributed
	// to the tenant, tokens/cost equal to the response usage block (contract C-5/C-13).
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

	// Balance seam read reflects the debit from the same linked store.
	got, err := m.Balance(ctx, tenant)
	if err != nil {
		t.Fatalf("Balance: %v", err)
	}
	if got.BillingAccountID != "op-root" || got.BalanceMicro != startMicro-wantCostMicro {
		t.Fatalf("Balance read = %+v, want terminus op-root at %d", got, startMicro-wantCostMicro)
	}

	// The linked store actually holds exactly one recorded event.
	if n := len(d.Recorder.Events()); n != 1 {
		t.Fatalf("recorded events = %d, want 1", n)
	}
}

// TestNestedSubWalletDepletedReturns402 — Reserve on a depleted nested sub-wallet
// returns the oracle 402 and streams no tokens (C-7).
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

// TestUnknownKeyRejectedByLinkedResolver — an unknown key is a 401 from the linked
// resolver, not adjudicated by any freerouter-local table (C-2).
func TestUnknownKeyRejectedByLinkedResolver(t *testing.T) {
	ctx := context.Background()
	m, _ := bootNestedMeter(t, 5_000_000)
	if _, err := m.Resolve(ctx, "fr-sk-ffffffffffffffffffffffffffffffff"); !errors.Is(err, metering.ErrUnauthorized) {
		t.Fatalf("Resolve err = %v, want ErrUnauthorized", err)
	} else if s := metering.HTTPStatus(err); s != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", s)
	}
}

// TestReleaseRefundsFully — Release on a provider error restores the full hold (C-9
// inverse: zero tokens delivered).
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

// TestC18StreamDeadlineBelowReservationTTL — the numeric C-18 invariant: freerouter's
// stream deadline is strictly below the LINKED library's reservation TTL, read from
// the metering library itself (not a copied constant).
func TestC18StreamDeadlineBelowReservationTTL(t *testing.T) {
	ttl := frmeter.ReservationTTL()
	if ttl <= 0 {
		t.Fatalf("linked ReservationTTL = %v, want > 0", ttl)
	}
	if frmeter.StreamMaxDuration >= ttl {
		t.Fatalf("StreamMaxDuration %v must be < linked ReservationTTL %v (CONTRACT-EGRESS-4)", frmeter.StreamMaxDuration, ttl)
	}
}

// TestRateLimitedKeyReturns429 — a key with RPM=N admits N reservations within the window;
// the (N+1)th returns ErrRateLimited mapped to HTTP 429 (parity epic #10), carrying a header
// snapshot, and — critically — the rate-limited request touches NOTHING: no reservation is
// minted and the billing terminus balance reflects EXACTLY the N admitted holds, no more.
func TestRateLimitedKeyReturns429(t *testing.T) {
	ctx := context.Background()
	const startMicro = 5_000_000
	d := metering.NewInMemoryDev()
	if err := d.SeedBillingRoot(ctx, "op-root", "sandbox", 0, startMicro); err != nil {
		t.Fatalf("seed root: %v", err)
	}
	// validKey resolves to op-root (its own billing terminus), with RPM=2 and no spend cap.
	if err := d.MintKey(ctx, validKey, "op-root", "", metering.RoleTenant, 0, 0, metering.WithRateLimit(2, 0)); err != nil {
		t.Fatalf("mint key: %v", err)
	}
	d.SetPrice("gpt-x", metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0})
	var m frmeter.Meter = d.Meter

	tenant, err := m.Resolve(ctx, validKey)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	est, err := m.EstimateMicro(ctx, tenant, "gpt-x", 1000)
	if err != nil {
		t.Fatalf("EstimateMicro: %v", err)
	}

	// The first two reservations pass (RPM=2).
	if _, err := m.Reserve(ctx, tenant, est); err != nil {
		t.Fatalf("Reserve 1: %v", err)
	}
	if _, err := m.Reserve(ctx, tenant, est); err != nil {
		t.Fatalf("Reserve 2: %v", err)
	}

	// The third exceeds the window → ErrRateLimited / 429 with a header snapshot.
	_, err = m.Reserve(ctx, tenant, est)
	if !errors.Is(err, metering.ErrRateLimited) {
		t.Fatalf("Reserve 3 err = %v, want ErrRateLimited", err)
	}
	if s := metering.HTTPStatus(err); s != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", s)
	}
	snap, ok := metering.RateLimitInfo(err)
	if !ok {
		t.Fatal("429 carried no rate-limit snapshot")
	}
	if snap.Limit != 2 || snap.Remaining != 0 || snap.RetryAfter <= 0 {
		t.Fatalf("snapshot = %+v, want Limit=2 Remaining=0 RetryAfter>0", snap)
	}
	// The rate-limited Reserve did NOTHING to the ledger: the terminus moved by exactly the
	// two admitted holds (2*est), never a third.
	rec, err := d.Balances.GetBalance(ctx, "op-root")
	if err != nil {
		t.Fatalf("get terminus balance: %v", err)
	}
	if rec.BalanceMicro != startMicro-2*est {
		t.Fatalf("terminus balance = %d, want %d (exactly two holds; the 429 reserved nothing)", rec.BalanceMicro, startMicro-2*est)
	}
	if n := len(d.Recorder.Events()); n != 0 {
		t.Fatalf("recorded events = %d, want 0 (no settle on a rate-limited request)", n)
	}
}

func terminusBalance(t *testing.T, ctx context.Context, d *metering.Dev) int64 {
	t.Helper()
	rec, err := d.Balances.GetBalance(ctx, "op-root")
	if err != nil {
		t.Fatalf("get terminus balance: %v", err)
	}
	return rec.BalanceMicro
}
