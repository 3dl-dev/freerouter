package serve

import (
	"errors"
	"fmt"
	"sync"
)

// Admission failures. Each is distinct so the gateway maps a refusal to the right status and
// tests assert the exact guard that fired.
var (
	// ErrNotSelfOwned is guard-4: in testnet-settlement mode the seller refuses to serve a
	// peer that is not on the operator's per-instance self-ownership allowlist. Testnet
	// vouchers carry zero real deterrent, so the seller only fronts real vendor spend for a
	// peer the operator has declared "me" (their own other instances). The allowlist is
	// operator-local config — no baked/global list (that would be a center, breaking the
	// mission's no-center + hoistable pillars).
	ErrNotSelfOwned = errors.New("serve: peer is not on the operator's self-ownership allowlist (testnet mode)")
	// ErrTooManyStreams is the conservative blast-radius cap: one concurrent stream per peer
	// until that peer has a clean on-chain redeem history.
	ErrTooManyStreams = errors.New("serve: peer already has the maximum concurrent streams open")
	// ErrCeilingExceeded is the rolling at-risk-$ ceiling: the peer's outstanding fronted
	// (delivered-but-unpaid) vendor spend plus this stream's first window would cross the
	// per-peer ceiling. It relaxes once the peer has a clean redeem history.
	ErrCeilingExceeded = errors.New("serve: peer at-risk vendor spend would exceed the rolling ceiling")
)

// Guard is the SELLER's structural admission control — guard-4 (self-ownership) plus the
// conservative cross-stream exposure ceiling (federation seller-serve §1d/§2). It is the
// seller-local mirror of the buyer's Allocator: per-chunk settlement bounds loss per STREAM,
// but nothing else bounds it ACROSS streams, so a self-owned (or spoofing) peer opening N
// streams could each risk one window of real vendor spend. Guard bounds that.
//
// Un-bypassability is STRUCTURAL, not a boolean callers must remember to check: the upstream
// call is reachable only through Server.ServeStream, which requires an Admission value, and an
// Admission can be minted ONLY by Guard.Admit (its fields are unexported, so no code OUTSIDE
// this package can fabricate one — the exact frmeter.Reservation pattern that gates
// core/egress.go). A caller that skips admission simply has no Admission to pass and the code
// does not compile.
type Guard struct {
	// Testnet gates guard-4. In testnet-settlement mode (the only mode this item builds for)
	// a non-allowlisted peer is refused. When false (a future real-value mode) self-ownership
	// is not the admission rule and the allowlist is not consulted — that mode's trust model
	// is a separate, reserved decision.
	Testnet bool
	// Allowlist is the operator's per-instance set of pubkeys it considers "me". Nil/empty in
	// testnet mode means the seller serves NOBODY (fail-closed) — an operator opts specific
	// peers in explicitly.
	Allowlist map[string]bool
	// MaxConcurrentPerPeer caps simultaneous streams from one peer. <=0 defaults to 1.
	MaxConcurrentPerPeer int
	// CeilingMicroPerPeer is the rolling at-risk vendor-spend ceiling per peer (µUSD). <=0
	// disables the ceiling (concurrency cap still applies).
	CeilingMicroPerPeer int64
	// CleanHistory reports whether a peer has a clean on-chain redeem history, relaxing the
	// ceiling (the "then relax" half of the conservative default). Nil => never relaxed.
	CleanHistory func(pubkeyHex string) bool

	mu     sync.Mutex
	active map[string]int   // pubkey -> currently-open streams
	atRisk map[string]int64 // pubkey -> fronted-but-unpaid vendor spend (µUSD)
}

// Admission is the opaque capability proving a peer passed self-ownership + blast-radius
// admission. Only Guard.Admit mints it; its fields are unexported, so no code outside this
// package can construct one. Server.ServeStream requires an Admission by value, so the
// upstream call is unreachable without a passing admission check run BEFORE it.
type Admission struct {
	guard  *Guard
	peer   string
	closed bool
}

// PubKey is the admitted peer's verified pubkey.
func (a *Admission) PubKey() string { return a.peer }

func (g *Guard) maxConcurrent() int {
	if g.MaxConcurrentPerPeer > 0 {
		return g.MaxConcurrentPerPeer
	}
	return 1
}

// Admit runs guard-4 (self-ownership, testnet) and the conservative blast-radius checks
// (concurrency + rolling ceiling) for a peer about to open a stream, reserving firstWindowMicro
// of at-risk vendor spend up front (the residual exposure of the first, pre-payment window).
// On success it returns an Admission and increments the peer's live counters; the caller MUST
// call Admission.Close when the stream ends to release the concurrency slot. On refusal NOTHING
// is mutated and NO upstream capability is produced.
func (g *Guard) Admit(pubkeyHex string, firstWindowMicro int64) (*Admission, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	// guard-4: self-ownership (testnet mode). Checked FIRST — a non-self-owned peer is
	// refused before any exposure accounting, and (by construction) before any upstream call.
	if g.Testnet && !g.Allowlist[pubkeyHex] {
		return nil, fmt.Errorf("%w: %s", ErrNotSelfOwned, pubkeyHex)
	}

	if g.active == nil {
		g.active = make(map[string]int)
		g.atRisk = make(map[string]int64)
	}
	if g.active[pubkeyHex] >= g.maxConcurrent() {
		return nil, fmt.Errorf("%w: %s has %d open", ErrTooManyStreams, pubkeyHex, g.active[pubkeyHex])
	}

	clean := g.CleanHistory != nil && g.CleanHistory(pubkeyHex)
	if g.CeilingMicroPerPeer > 0 && !clean {
		if firstWindowMicro < 0 {
			firstWindowMicro = 0
		}
		if g.atRisk[pubkeyHex]+firstWindowMicro > g.CeilingMicroPerPeer {
			return nil, fmt.Errorf("%w: %s at-risk %d + window %d > ceiling %d",
				ErrCeilingExceeded, pubkeyHex, g.atRisk[pubkeyHex], firstWindowMicro, g.CeilingMicroPerPeer)
		}
		g.atRisk[pubkeyHex] += firstWindowMicro
	}
	g.active[pubkeyHex]++
	return &Admission{guard: g, peer: pubkeyHex}, nil
}

// TryFront attempts to book `micro` of additional fronted (delivered-but-UNREDEEMED) at-risk
// vendor spend as the seller opens a further window ahead of payment, ENFORCING the per-peer
// at-risk ceiling WITHIN and ACROSS the peer's live streams. It returns false WITHOUT booking
// when the new exposure would cross the ceiling and the peer lacks a clean redeem history — the
// signal for the withhold-gate to HALT rather than front another window on
// authorized-but-unredeemed value. When the ceiling is disabled (<=0) or the peer has a clean
// history it books unconditionally and returns true.
//
// This is the fix for deferred-redeem-single-nonce-unbounds-within-stream-exposure: the Admit
// ceiling check alone bounds only the FIRST window, so a buyer keeping ONE nonce and escalating
// its authorized (signed) value across windows — nothing redeemed until close — could be fronted
// the entire completion's vendor cost on valid-but-unredeemed signatures. Gating every
// window-open through the SAME per-peer at-risk ceiling makes the operator's conservative ceiling
// the REAL exposure bound: redeemed value frees room (Settled), a bounce keeps the room consumed
// (exposure realized, no more served). Atomic under the guard mutex — no TOCTOU across the peer's
// concurrent streams.
func (a *Admission) TryFront(micro int64) bool {
	if a == nil {
		return false
	}
	if micro <= 0 {
		return true
	}
	g := a.guard
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.atRisk == nil {
		g.atRisk = make(map[string]int64)
	}
	clean := g.CleanHistory != nil && g.CleanHistory(a.peer)
	if g.CeilingMicroPerPeer > 0 && !clean {
		if g.atRisk[a.peer]+micro > g.CeilingMicroPerPeer {
			return false
		}
	}
	g.atRisk[a.peer] += micro
	return true
}

// Settled lowers the peer's at-risk vendor spend when a delivered window's voucher verifies and
// redeems (that exposure is now paid, freeing ceiling room for this and other streams). Never
// drives at-risk below zero.
func (a *Admission) Settled(micro int64) {
	if a == nil || micro <= 0 {
		return
	}
	a.guard.mu.Lock()
	defer a.guard.mu.Unlock()
	cur := a.guard.atRisk[a.peer]
	if cur-micro < 0 {
		a.guard.atRisk[a.peer] = 0
		return
	}
	a.guard.atRisk[a.peer] = cur - micro
}

// Close releases the concurrency slot. Any at-risk spend NOT settled by a redeemed voucher
// stays booked against the peer (the seller really lost that vendor cost), so a peer that keeps
// defaulting climbs its own ceiling and is refused further streams until it proves funding —
// the conservative "until a clean redeem history" posture. Idempotent.
func (a *Admission) Close() {
	if a == nil {
		return
	}
	a.guard.mu.Lock()
	defer a.guard.mu.Unlock()
	if a.closed {
		return
	}
	a.closed = true
	if a.guard.active[a.peer] > 0 {
		a.guard.active[a.peer]--
	}
}

// AtRisk reports a peer's current fronted-but-unpaid vendor spend (µUSD). Test/observability.
func (g *Guard) AtRisk(pubkeyHex string) int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.atRisk[pubkeyHex]
}

// Active reports a peer's currently-open stream count. Test/observability.
func (g *Guard) Active(pubkeyHex string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active[pubkeyHex]
}
