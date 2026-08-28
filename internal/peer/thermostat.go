package peer

// thermostat.go is the operator's USDC FLOAT thermostat (docs/design/federation-settlement.md
// §4.1/§5, freerouter-6bc): a ceiling/floor controller over the operator's own Wallet working
// balance.
//
//   - Above Ceiling  -> trigger an OFF-RAMP (drain the excess to USD; stubbed interface, real
//     licensed-exchanger integration is the mainnet-reserved tail, design RS1).
//   - Below Floor    -> trigger an ON-RAMP (top up from USD; stubbed interface).
//   - Below Floor AND the on-ramp is UNAVAILABLE -> FAIL STATIC: federation PAUSES (no new
//     peer/federated routing should be admitted) but LOCAL inference is NEVER touched — it is
//     a structurally separate call surface (the metering seam, internal/meter) that this file
//     has no handle on and never calls. That separation IS the fail-static property: a dead
//     float degrades federation, never the product's core local-inference path.
//
// Real custody + a real Circle/Coinbase off-ramp are the reserved mainnet go-live tail (this
// item's CONSTRAINTS); OnOffRamp is the seam production code will drive, and StubRamp is its
// no-op/testnet default.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
)

// RampSide names the direction of a stubbed on/off-ramp conversion.
type RampSide int

const (
	OnRamp RampSide = iota
	OffRamp
)

func (s RampSide) String() string {
	if s == OnRamp {
		return "on-ramp"
	}
	return "off-ramp"
}

// OnOffRamp is the EXTERNAL USDC<->USD conversion seam (design RS1: route the real
// conversion through a LICENSED exchanger so the operator is that exchanger's customer, not
// an MSB itself — a lawyer's call, reserved). Real custody hardening + the real
// Circle/Coinbase integration are the mainnet go-live tail; this item proves the thermostat's
// INVARIANT LOGIC against this interface only.
type OnOffRamp interface {
	// Available reports whether a ramp conversion can be attempted right now in the given
	// direction. Thermostat.Check's fail-static path checks this for OnRamp before ever
	// pausing federation — an on-ramp that is down (not merely slow) is what trips fail-static.
	Available(ctx context.Context, side RampSide) bool
	// Execute performs (a stub: records) a ramp of amountMicro in the given direction.
	Execute(ctx context.Context, side RampSide, amountMicro int64) error
}

// RampCall records one StubRamp.Execute invocation — what the thermostat asked for, for a
// test to assert against directly rather than re-deriving from the thermostat's own state.
type RampCall struct {
	Side        RampSide
	AmountMicro int64
}

// StubRamp is the no-op default OnOffRamp (this item's CONSTRAINTS: "put the on/off-ramp
// behind an interface with a stub/no-op default"). It records what it was asked to do without
// touching any real exchanger. OnAvailable/OffAvailable let a caller simulate an unavailable
// ramp — in particular, OnAvailable:false is exactly the fail-static trigger.
type StubRamp struct {
	OnAvailable  bool
	OffAvailable bool
	// ExecErr, when set, makes every Execute call fail — for exercising the "ramp attempted
	// but the conversion itself failed" path distinctly from "ramp unavailable."
	ExecErr error

	mu    sync.Mutex
	calls []RampCall
}

func (s *StubRamp) Available(_ context.Context, side RampSide) bool {
	if side == OnRamp {
		return s.OnAvailable
	}
	return s.OffAvailable
}

func (s *StubRamp) Execute(_ context.Context, side RampSide, amountMicro int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ExecErr != nil {
		return s.ExecErr
	}
	s.calls = append(s.calls, RampCall{Side: side, AmountMicro: amountMicro})
	return nil
}

// Calls returns a copy of every Execute call recorded so far, in order.
func (s *StubRamp) Calls() []RampCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]RampCall, len(s.calls))
	copy(out, s.calls)
	return out
}

// ErrFederationPaused is what a federation-routing guard should surface while a
// FederationGate is paused — provided here so a caller has a stable sentinel to check
// against, though this package itself never wires it into routing (out of this item's
// scope; see CLAUDE.md's product/metering boundary — federation routing wiring is a
// separate, later integration).
var ErrFederationPaused = errors.New("peer: federation paused (fail-static) — float below floor and on-ramp unavailable")

// FederationGate is the fail-static pause switch: Thermostat.Check trips it when the float
// runs dry with no on-ramp available. It is DELIBERATELY the ONLY thing the thermostat
// touches on a fail-static trip — nothing in this package ever reads it from a local
// inference path, which is what makes the failure mode STATIC (federation off) rather than
// CLOSED (everything off). RefuseFederatedRouting is the one check a federation-routing
// guard would consult; a local-inference path has no reason to call it and this package
// never does.
type FederationGate struct {
	paused atomic.Bool
}

// Pause marks federation paused. Idempotent.
func (g *FederationGate) Pause() { g.paused.Store(true) }

// Resume clears a pause — called when the float recovers (Thermostat.Check sees Floor <=
// balance again, or a later on-ramp succeeds). Idempotent.
func (g *FederationGate) Resume() { g.paused.Store(false) }

// Paused reports the current pause state.
func (g *FederationGate) Paused() bool { return g.paused.Load() }

// RefuseFederatedRouting is the guard a federation-routing path would call: it returns
// ErrFederationPaused while paused, nil otherwise. Never call this from a local-inference
// path — that separation is the fail-static invariant.
func (g *FederationGate) RefuseFederatedRouting() error {
	if g.Paused() {
		return ErrFederationPaused
	}
	return nil
}

// Action names what Thermostat.Check did.
type Action int

const (
	ActionNone Action = iota
	ActionOffRamp
	ActionOnRamp
	ActionPausedFailStatic
)

func (a Action) String() string {
	switch a {
	case ActionOffRamp:
		return "off-ramp"
	case ActionOnRamp:
		return "on-ramp"
	case ActionPausedFailStatic:
		return "paused-fail-static"
	default:
		return "none"
	}
}

// Thermostat is the ceiling/floor controller over one Wallet's working balance.
type Thermostat struct {
	Ceiling int64 // above this, drain excess to USD
	Floor   int64 // below this, top up from USD
	Ramp    OnOffRamp
	Gate    *FederationGate // paused/resumed on fail-static trips and recoveries; may be nil
}

// Check evaluates balanceMicro against Ceiling/Floor and fires the appropriate ramp trigger,
// or fail-static PAUSES federation (via Gate) if the float is below Floor and the on-ramp is
// unavailable. It touches NOTHING beyond Ramp and Gate — in particular it has no handle on
// any local-inference path, so a fail-static pause structurally cannot block local inference.
func (t *Thermostat) Check(ctx context.Context, balanceMicro int64) (Action, error) {
	switch {
	case balanceMicro > t.Ceiling:
		excess := balanceMicro - t.Ceiling
		if err := t.Ramp.Execute(ctx, OffRamp, excess); err != nil {
			return ActionNone, fmt.Errorf("peer: off-ramp trigger: %w", err)
		}
		return ActionOffRamp, nil

	case balanceMicro < t.Floor:
		if !t.Ramp.Available(ctx, OnRamp) {
			if t.Gate != nil {
				t.Gate.Pause()
			}
			return ActionPausedFailStatic, nil
		}
		shortfall := t.Floor - balanceMicro
		if err := t.Ramp.Execute(ctx, OnRamp, shortfall); err != nil {
			return ActionNone, fmt.Errorf("peer: on-ramp trigger: %w", err)
		}
		if t.Gate != nil {
			t.Gate.Resume() // float is being replenished — clear any prior fail-static pause
		}
		return ActionOnRamp, nil

	default:
		return ActionNone, nil
	}
}
