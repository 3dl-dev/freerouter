package peer

// GROUND SOURCE: Thermostat.Check is driven with a real StubRamp (still real Go code, no
// mocking framework) across the ceiling/floor/fail-static states, and the fail-static test
// additionally drives a REAL, independent metering.Runtime + Provisioner "local inference"
// request to prove a paused FederationGate never touches it — not asserted, exercised.

import (
	"context"
	"errors"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/provision"
)

// TestThermostat_AboveCeiling_TriggersOffRamp drives the balance above Ceiling and asserts
// the off-ramp fires for exactly the excess.
func TestThermostat_AboveCeiling_TriggersOffRamp(t *testing.T) {
	ramp := &StubRamp{OnAvailable: true, OffAvailable: true}
	th := &Thermostat{Ceiling: 10_000_000, Floor: 1_000_000, Ramp: ramp}

	action, err := th.Check(context.Background(), 12_500_000)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if action != ActionOffRamp {
		t.Fatalf("action = %v, want ActionOffRamp", action)
	}
	calls := ramp.Calls()
	if len(calls) != 1 {
		t.Fatalf("off-ramp calls = %d, want 1", len(calls))
	}
	if calls[0].Side != OffRamp || calls[0].AmountMicro != 2_500_000 {
		t.Fatalf("off-ramp call = %+v, want {OffRamp 2500000}", calls[0])
	}
}

// TestThermostat_BelowFloor_OnRampAvailable_TriggersOnRamp drives the balance below Floor
// with the on-ramp available and asserts it fires for exactly the shortfall — no pause.
func TestThermostat_BelowFloor_OnRampAvailable_TriggersOnRamp(t *testing.T) {
	ramp := &StubRamp{OnAvailable: true, OffAvailable: true}
	gate := &FederationGate{}
	th := &Thermostat{Ceiling: 10_000_000, Floor: 2_000_000, Ramp: ramp, Gate: gate}

	action, err := th.Check(context.Background(), 500_000)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if action != ActionOnRamp {
		t.Fatalf("action = %v, want ActionOnRamp", action)
	}
	calls := ramp.Calls()
	if len(calls) != 1 || calls[0].Side != OnRamp || calls[0].AmountMicro != 1_500_000 {
		t.Fatalf("on-ramp calls = %+v, want one {OnRamp 1500000}", calls)
	}
	if gate.Paused() {
		t.Fatalf("federation should not be paused when the on-ramp is available")
	}
}

// TestThermostat_InRange_NoAction proves the thermostat is quiet between Floor and Ceiling —
// no ramp call, no pause.
func TestThermostat_InRange_NoAction(t *testing.T) {
	ramp := &StubRamp{OnAvailable: true, OffAvailable: true}
	gate := &FederationGate{}
	th := &Thermostat{Ceiling: 10_000_000, Floor: 2_000_000, Ramp: ramp, Gate: gate}

	action, err := th.Check(context.Background(), 5_000_000)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if action != ActionNone {
		t.Fatalf("action = %v, want ActionNone", action)
	}
	if len(ramp.Calls()) != 0 {
		t.Fatalf("expected no ramp calls in-range, got %+v", ramp.Calls())
	}
	if gate.Paused() {
		t.Fatalf("federation should not be paused in-range")
	}
}

// TestThermostat_BelowFloor_OnRampUnavailable_FailsStatic_LocalInferenceUnaffected is the
// core done-condition (c): below Floor with the on-ramp UNAVAILABLE fail-statics — federation
// PAUSES — while a completely independent LOCAL inference request (a real metering.Runtime +
// Provisioner Reserve/Settle, structurally unreachable from Thermostat/FederationGate) still
// succeeds. This proves fail-STATIC, not fail-CLOSED: the pause degrades federation only.
func TestThermostat_BelowFloor_OnRampUnavailable_FailsStatic_LocalInferenceUnaffected(t *testing.T) {
	ramp := &StubRamp{OnAvailable: false, OffAvailable: true} // the trigger: on-ramp is DOWN
	gate := &FederationGate{}
	th := &Thermostat{Ceiling: 10_000_000, Floor: 2_000_000, Ramp: ramp, Gate: gate}

	action, err := th.Check(context.Background(), 500_000)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if action != ActionPausedFailStatic {
		t.Fatalf("action = %v, want ActionPausedFailStatic", action)
	}
	if len(ramp.Calls()) != 0 {
		t.Fatalf("expected NO on-ramp Execute call when unavailable, got %+v", ramp.Calls())
	}
	if !gate.Paused() {
		t.Fatalf("federation should be PAUSED (fail-static) when below floor with no on-ramp")
	}
	if err := gate.RefuseFederatedRouting(); !errors.Is(err, ErrFederationPaused) {
		t.Fatalf("federated routing guard should refuse while paused, got: %v", err)
	}

	// ── Local inference: a REAL, entirely separate metering round-trip ──────────────────
	// This runtime/provisioner is never given to Thermostat or FederationGate — there is no
	// handle by which the pause above could reach it. If fail-static were actually
	// fail-CLOSED, some shared switch would need to block this too; none exists.
	ctx := context.Background()
	rt, err := metering.Open(metering.RuntimeConfig{})
	if err != nil {
		t.Fatalf("open local metering runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	prov := provision.NewDev(rt, rt.Meter)
	rt.SetPrice("local-vendor|local-model", metering.Price{OutputPerMTok: 1.0})

	signup, err := prov.Signup(ctx, "local-inference-tenant")
	if err != nil {
		t.Fatalf("signup local tenant: %v", err)
	}
	tenant, err := rt.Meter.Resolve(ctx, signup.Bearer)
	if err != nil {
		t.Fatalf("resolve local tenant: %v", err)
	}
	if _, err := prov.TopUp(ctx, tenant, 1_000_000); err != nil {
		t.Fatalf("fund local tenant: %v", err)
	}

	res, err := rt.Meter.Reserve(ctx, tenant, 10_000)
	if err != nil {
		t.Fatalf("local inference reserve FAILED while federation is paused — fail-static violated: %v", err)
	}
	if _, err := rt.Meter.Settle(ctx, res, metering.Usage{OutputTokens: 10_000, ModelID: "local-model", Vendor: "local-vendor"}); err != nil {
		t.Fatalf("local inference settle FAILED while federation is paused — fail-static violated: %v", err)
	}
}

// TestThermostat_FloatRecovers_ResumesFederation proves the pause is not permanent: once the
// on-ramp becomes available and a subsequent Check succeeds, the gate resumes.
func TestThermostat_FloatRecovers_ResumesFederation(t *testing.T) {
	ramp := &StubRamp{OnAvailable: false, OffAvailable: true}
	gate := &FederationGate{}
	th := &Thermostat{Ceiling: 10_000_000, Floor: 2_000_000, Ramp: ramp, Gate: gate}

	if _, err := th.Check(context.Background(), 500_000); err != nil {
		t.Fatalf("check: %v", err)
	}
	if !gate.Paused() {
		t.Fatalf("expected paused after on-ramp-unavailable trip")
	}

	ramp.OnAvailable = true // the operator's on-ramp partner comes back up
	action, err := th.Check(context.Background(), 500_000)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if action != ActionOnRamp {
		t.Fatalf("action = %v, want ActionOnRamp", action)
	}
	if gate.Paused() {
		t.Fatalf("expected federation resumed once the on-ramp recovered")
	}
}

// TestThermostat_RampExecuteFails_DoesNotFalselyPause proves a distinct failure mode: the
// on-ramp is AVAILABLE but the conversion attempt itself errors (e.g. a transient exchanger
// fault) — this is NOT the fail-static trigger (that is specifically unavailability), so
// federation must not be paused for a transient execute error.
func TestThermostat_RampExecuteFails_DoesNotFalselyPause(t *testing.T) {
	ramp := &StubRamp{OnAvailable: true, ExecErr: errors.New("exchanger timeout")}
	gate := &FederationGate{}
	th := &Thermostat{Ceiling: 10_000_000, Floor: 2_000_000, Ramp: ramp, Gate: gate}

	action, err := th.Check(context.Background(), 500_000)
	if err == nil {
		t.Fatalf("expected the on-ramp execute error to propagate")
	}
	if action != ActionNone {
		t.Fatalf("action = %v, want ActionNone on an execute error", action)
	}
	if gate.Paused() {
		t.Fatalf("a transient execute failure is not the fail-static trigger — must not pause")
	}
}
