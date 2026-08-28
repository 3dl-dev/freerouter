package core_test

// GROUND SOURCE (real linked SQLite meter + real DevProvisioner, nothing mocked at the meter
// boundary): the PROVIDER PAYOUT orchestrator over POST /api/v1/payouts (freerouter-4ba,
// outcomes 9/10/11). The provider's accrued sub-wallet balance is the source of truth; every
// decrement/refund is a real ledger write read back through Meter.Balance. Only the external
// payment processor is a stand-in (the polar fake) — no real money and no external network.
//
// Test bar #2:
//   - happy path pays ONCE and decrements the provider balance ONCE;
//   - payout > accrued balance → 402, NO transfer, balance unchanged;
//   - transfer FAILURE → balance refunded (restored to pre-payout) + record failed;
//   - a retry of an already-paid payout does NOT double-pay (Resume idempotency);
//   - non-provider caller → 403;
//   - missing payout config → 503.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/pay"
	"github.com/3dl-dev/freerouter/internal/pay/polar"
	"github.com/3dl-dev/freerouter/internal/provision"
)

type payoutFixture struct {
	rt       *metering.Runtime
	prov     *provision.DevProvisioner
	orch     *pay.Orchestrator
	fake     *polar.FakePayoutClient
	dests    *pay.MemoryDestinationStore
	srv      *httptest.Server
	provKey  string
	provID   string
	consuKey string
}

// newPayoutFixture boots a real linked SQLite meter, a real DevProvisioner over it, a provider
// tenant funded with accruedMicro of earnings and a set payout destination, plus a consumer
// tenant (non-provider). The payout route is wired with the polar fake processor.
func newPayoutFixture(t *testing.T, accruedMicro int64) *payoutFixture {
	t.Helper()
	ctx := context.Background()
	rt, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendSQLite, DSN: filepath.Join(t.TempDir(), "meter.db")})
	if err != nil {
		t.Fatalf("open runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if err := rt.SeedBillingRoot(ctx, "op-root", "sandbox", 0, 0); err != nil {
		t.Fatalf("seed op-root: %v", err)
	}
	prov := provision.NewDev(rt, rt.Meter, provision.WithParentAccountID("op-root"))

	provSR, err := prov.SignupProvider(ctx, "acme")
	if err != nil {
		t.Fatalf("signup provider: %v", err)
	}
	if accruedMicro > 0 {
		if err := prov.AccrueProviderEarning(ctx, provSR.AccountID, accruedMicro); err != nil {
			t.Fatalf("accrue provider earning: %v", err)
		}
	}
	consuSR, err := prov.Signup(ctx, "buyer")
	if err != nil {
		t.Fatalf("signup consumer: %v", err)
	}

	fake := polar.NewFakePayoutClient()
	dests := pay.NewMemoryDestinationStore()
	if err := dests.SetDestination(ctx, provSR.AccountID, "polar_conn_1"); err != nil {
		t.Fatalf("set destination: %v", err)
	}
	orch := pay.NewOrchestrator(prov, rt.Meter, fake, dests)

	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: rt.Meter, Provisioner: prov, Payouts: orch}))
	t.Cleanup(srv.Close)

	return &payoutFixture{
		rt: rt, prov: prov, orch: orch, fake: fake, dests: dests, srv: srv,
		provKey: provSR.Bearer, provID: provSR.AccountID, consuKey: consuSR.Bearer,
	}
}

func (f *payoutFixture) balanceMicro(t *testing.T) int64 {
	t.Helper()
	rec, err := f.rt.Balances.GetBalance(context.Background(), f.provID)
	if err != nil {
		t.Fatalf("read provider balance: %v", err)
	}
	return rec.BalanceMicro
}

func (f *payoutFixture) postPayout(t *testing.T, bearer string, body any) (*http.Response, core.PayoutResponse) {
	t.Helper()
	resp := postJSON(t, f.srv, "/api/v1/payouts", bearer, body)
	var out core.PayoutResponse
	if resp.Header.Get("Content-Type") == "application/json" {
		_ = json.NewDecoder(resp.Body).Decode(&out)
	}
	resp.Body.Close()
	return resp, out
}

// TestPayout_HappyPath_PaysOnceAndDecrementsOnce — outcome 10 core DoD.
func TestPayout_HappyPath_PaysOnceAndDecrementsOnce(t *testing.T) {
	f := newPayoutFixture(t, 5_000_000) // $5 accrued
	start := f.balanceMicro(t)
	if start != 5_000_000 {
		t.Fatalf("start balance = %d, want 5_000_000", start)
	}

	resp, out := f.postPayout(t, f.provKey, core.PayoutRequest{AmountUSD: 2})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("payout status = %d, want 200", resp.StatusCode)
	}
	if out.Data.Status != pay.StatusPaid {
		t.Fatalf("record status = %q, want paid", out.Data.Status)
	}
	if out.Data.TransferID == "" {
		t.Fatal("paid record has empty transfer id")
	}
	if out.Data.AmountMicro != 2_000_000 {
		t.Fatalf("payout amount = %d, want 2_000_000", out.Data.AmountMicro)
	}
	if got := f.balanceMicro(t); got != 3_000_000 {
		t.Fatalf("balance after payout = %d, want 3_000_000 (decremented once)", got)
	}
	if c := f.fake.Count(); c != 1 {
		t.Fatalf("processor transfers = %d, want exactly 1", c)
	}
}

// TestPayout_DefaultsToFullBalance — a non-positive amount withdraws the full accrued balance.
func TestPayout_DefaultsToFullBalance(t *testing.T) {
	f := newPayoutFixture(t, 4_000_000)
	resp, out := f.postPayout(t, f.provKey, core.PayoutRequest{}) // amount omitted → full balance
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("payout status = %d, want 200", resp.StatusCode)
	}
	if out.Data.AmountMicro != 4_000_000 {
		t.Fatalf("defaulted amount = %d, want full 4_000_000", out.Data.AmountMicro)
	}
	if got := f.balanceMicro(t); got != 0 {
		t.Fatalf("balance after full payout = %d, want 0", got)
	}
}

// TestPayout_ExceedsBalance_402_NoTransfer_BalanceUnchanged.
func TestPayout_ExceedsBalance_402(t *testing.T) {
	f := newPayoutFixture(t, 5_000_000)
	start := f.balanceMicro(t)

	resp, _ := f.postPayout(t, f.provKey, core.PayoutRequest{AmountUSD: 100}) // > $5 accrued
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("over-balance payout status = %d, want 402", resp.StatusCode)
	}
	if got := f.balanceMicro(t); got != start {
		t.Fatalf("balance after rejected payout = %d, want unchanged %d", got, start)
	}
	if c := f.fake.Count(); c != 0 {
		t.Fatalf("processor transfers after rejection = %d, want 0 (no transfer)", c)
	}
}

// TestPayout_TransferFailure_RefundsBalance — the money-safety DoD: a failed external
// transfer restores the provider's accrued balance (reserve→settle→refund) and marks failed.
func TestPayout_TransferFailure_RefundsBalance(t *testing.T) {
	f := newPayoutFixture(t, 5_000_000)
	start := f.balanceMicro(t)
	f.fake.FailNext(nil) // next transfer fails

	resp, out := f.postPayout(t, f.provKey, core.PayoutRequest{AmountUSD: 2})
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("failed-transfer status = %d, want 502", resp.StatusCode)
	}
	if out.Data.Status != pay.StatusFailed {
		t.Fatalf("record status = %q, want failed", out.Data.Status)
	}
	if got := f.balanceMicro(t); got != start {
		t.Fatalf("balance after refund = %d, want restored to %d", got, start)
	}
	if c := f.fake.Count(); c != 0 {
		t.Fatalf("processor recorded %d transfers on a failed send, want 0", c)
	}
}

// TestPayout_RetryDoesNotDoublePay — re-driving an already-paid payout (crash recovery via
// Resume) is a no-op: balance stays decremented once and the processor sent once. Idempotency
// comes from the Disburse reference (payout-id) + the processor idempotency key (payout-id).
func TestPayout_RetryDoesNotDoublePay(t *testing.T) {
	f := newPayoutFixture(t, 5_000_000)
	resp, out := f.postPayout(t, f.provKey, core.PayoutRequest{AmountUSD: 2})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("payout status = %d, want 200", resp.StatusCode)
	}
	afterFirst := f.balanceMicro(t)
	if afterFirst != 3_000_000 {
		t.Fatalf("balance after first payout = %d, want 3_000_000", afterFirst)
	}

	// Crash recovery: re-drive the SAME payout id. Must not decrement or send again.
	again, err := f.orch.Resume(context.Background(), out.Data.ID)
	if err != nil {
		t.Fatalf("resume paid payout: %v", err)
	}
	if again.Status != pay.StatusPaid || again.TransferID != out.Data.TransferID {
		t.Fatalf("resumed record = %+v, want unchanged paid record", again)
	}
	if got := f.balanceMicro(t); got != afterFirst {
		t.Fatalf("balance after retry = %d, want unchanged %d (no double-decrement)", got, afterFirst)
	}
	if c := f.fake.Count(); c != 1 {
		t.Fatalf("processor transfers after retry = %d, want 1 (no double-send)", c)
	}
}

// TestPayout_NonProvider_403 — a consumer (non-provider) tenant cannot pay out.
func TestPayout_NonProvider_403(t *testing.T) {
	f := newPayoutFixture(t, 5_000_000)
	resp, _ := f.postPayout(t, f.consuKey, core.PayoutRequest{AmountUSD: 1})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-provider payout status = %d, want 403", resp.StatusCode)
	}
	if c := f.fake.Count(); c != 0 {
		t.Fatalf("processor sent %d for a forbidden caller, want 0", c)
	}
}

// TestPayout_Unauthenticated_401 — no Bearer at all is a 401 before the provider gate.
func TestPayout_Unauthenticated_401(t *testing.T) {
	f := newPayoutFixture(t, 5_000_000)
	resp, _ := f.postPayout(t, "", core.PayoutRequest{AmountUSD: 1})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated payout status = %d, want 401", resp.StatusCode)
	}
}

// TestPayout_NoDestination_400 — a provider that has set no payout destination is a 400 and
// nothing is decremented.
func TestPayout_NoDestination_400(t *testing.T) {
	f := newPayoutFixture(t, 5_000_000)
	// Clear the destination set by the fixture.
	f.dests = pay.NewMemoryDestinationStore()
	orch := pay.NewOrchestrator(f.prov, f.rt.Meter, f.fake, f.dests)
	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: f.rt.Meter, Provisioner: f.prov, Payouts: orch}))
	defer srv.Close()

	resp := postJSON(t, srv, "/api/v1/payouts", f.provKey, core.PayoutRequest{AmountUSD: 1})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("no-destination payout status = %d, want 400", resp.StatusCode)
	}
	if got := f.balanceMicro(t); got != 5_000_000 {
		t.Fatalf("balance after no-destination reject = %d, want unchanged 5_000_000", got)
	}
}

// TestPayout_MissingConfig_503 — the route is gated by RequireProvider (a provider passes the
// gate) but serves a clean 503 when no Payouts orchestrator is configured (operator-reserved
// go-live). The rest of the gateway is unaffected.
func TestPayout_MissingConfig_503(t *testing.T) {
	f := newPayoutFixture(t, 5_000_000)
	// A handler with the SAME meter + provisioner but NO Payouts wired.
	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: f.rt.Meter, Provisioner: f.prov}))
	defer srv.Close()

	resp := postJSON(t, srv, "/api/v1/payouts", f.provKey, core.PayoutRequest{AmountUSD: 1})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured payout status = %d, want 503", resp.StatusCode)
	}
}
