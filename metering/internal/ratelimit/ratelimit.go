// Package ratelimit enforces per-key request- and token-rate windows (RPM/TPM) as a
// PRE-FLIGHT admission gate, entirely independent of the spending/balance money path.
// It is generic: a caller is an opaque string id, the limits are plain ints (0 =
// unlimited on that axis). The window is a sliding 60-second log kept per key.
//
// State is IN-MEMORY and resets on process restart — the same semantics the budget
// counters document for their in-process counters. A rate limiter is a smoothing gate,
// not a ledger: a restart briefly resets the window, which fails OPEN (a few extra
// requests admitted right after a cold start), never closed.
//
// Extraction invariant: this package imports only the standard library. It carries no
// product vocabulary — RPM/TPM are plain requests/tokens per minute, keyed by an opaque
// id — so it graduates to forge 2.0 with the rest of metering/ untouched.
package ratelimit

import (
	"sync"
	"time"
)

// Window is the rolling interval RPM/TPM are measured over.
const Window = time.Minute

// Limit is a per-key rate configuration. A non-positive value on an axis means that axis
// is unlimited.
type Limit struct {
	RPM int // max admitted requests per Window; <= 0 = unlimited
	TPM int // max consumed tokens per Window; <= 0 = unlimited
}

// Unlimited reports whether neither axis constrains the key (the common default).
func (l Limit) Unlimited() bool { return l.RPM <= 0 && l.TPM <= 0 }

// Decision is the outcome of an admission check plus the snapshot a caller shapes into
// X-RateLimit-* / Retry-After response headers.
type Decision struct {
	Allowed    bool          // whether the request may proceed (and a slot was consumed)
	Limit      int           // the request cap in force (RPM, or TPM when RPM is unset)
	Remaining  int           // requests left in the current window (0 when limited)
	Reset      time.Time     // when the window next frees a slot (oldest entry ages out)
	RetryAfter time.Duration // how long to wait before retrying; > 0 only when !Allowed
}

// Limiter is a concurrency-safe per-key sliding-window rate limiter. The zero value is
// not usable; construct with New / NewWithClock.
type Limiter struct {
	mu   sync.Mutex
	now  func() time.Time
	keys map[string]*window
}

type window struct {
	reqs []time.Time  // admitted-request timestamps within the last Window
	toks []tokenEvent // consumed-token events within the last Window
}

type tokenEvent struct {
	at time.Time
	n  int
}

// New returns a Limiter driven by the wall clock.
func New() *Limiter { return NewWithClock(time.Now) }

// NewWithClock returns a Limiter driven by the given clock — the seam tests inject a
// controllable clock to exercise window expiry deterministically.
func NewWithClock(now func() time.Time) *Limiter {
	return &Limiter{now: now, keys: make(map[string]*window)}
}

// Admit checks whether a request from key id may proceed under lim. When it may, it
// RECORDS the request (consuming one RPM slot) and returns Allowed=true. When the RPM or
// TPM window is already exhausted it records NOTHING and returns Allowed=false with a
// Retry hint. An unlimited config always admits and records nothing (zero overhead).
func (l *Limiter) Admit(id string, lim Limit) Decision {
	if lim.Unlimited() {
		return Decision{Allowed: true}
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	cutoff := now.Add(-Window)
	w := l.keys[id]
	if w == nil {
		w = &window{}
		l.keys[id] = w
	}
	w.reqs = pruneTimes(w.reqs, cutoff)
	w.toks = pruneTokens(w.toks, cutoff)

	limitVal := lim.RPM
	if limitVal <= 0 {
		limitVal = lim.TPM
	}

	// TPM gate: reject when the window's already-recorded tokens meet or exceed the cap.
	// Tokens are recorded at settle (RecordTokens), so this bounds the NEXT request off the
	// PRIOR window's consumption — a request is admitted, then blows the budget, then the
	// following requests are gated until the window drains.
	if lim.TPM > 0 && sumTokens(w.toks) >= lim.TPM {
		return limitedDecision(limitVal, now, w.toks[0].at.Add(Window))
	}

	// RPM gate: reject when the window already holds RPM admitted requests.
	if lim.RPM > 0 && len(w.reqs) >= lim.RPM {
		return limitedDecision(limitVal, now, w.reqs[0].Add(Window))
	}

	// Admit: consume one request slot.
	w.reqs = append(w.reqs, now)
	remaining := 0
	if lim.RPM > 0 {
		remaining = lim.RPM - len(w.reqs)
		if remaining < 0 {
			remaining = 0
		}
	}
	reset := now.Add(Window)
	if len(w.reqs) > 0 {
		reset = w.reqs[0].Add(Window)
	}
	return Decision{Allowed: true, Limit: limitVal, Remaining: remaining, Reset: reset}
}

// RecordTokens adds tokens consumed by key id to its rolling token window, for TPM
// accounting. It is called AFTER a request settles with the actual token count. A
// non-positive count is a no-op. Callers with no TPM cap can skip it (the meter does),
// so a key that never opts into TPM accrues no token state.
func (l *Limiter) RecordTokens(id string, tokens int) {
	if tokens <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	w := l.keys[id]
	if w == nil {
		w = &window{}
		l.keys[id] = w
	}
	w.toks = pruneTokens(w.toks, now.Add(-Window))
	w.toks = append(w.toks, tokenEvent{at: now, n: tokens})
}

// limitedDecision builds a rejected Decision whose Retry-After / Reset point at when the
// oldest in-window entry ages out and frees capacity. Retry-After is floored at 1s so a
// client never busy-loops on a sub-second hint.
func limitedDecision(limitVal int, now, reset time.Time) Decision {
	retry := reset.Sub(now)
	if retry < time.Second {
		retry = time.Second
	}
	return Decision{Allowed: false, Limit: limitVal, Remaining: 0, Reset: reset, RetryAfter: retry}
}

// pruneTimes drops leading timestamps at or before cutoff (the log is append-ordered, so
// the expired entries are always a prefix).
func pruneTimes(ts []time.Time, cutoff time.Time) []time.Time {
	i := 0
	for i < len(ts) && !ts[i].After(cutoff) {
		i++
	}
	return ts[i:]
}

// pruneTokens drops leading token events at or before cutoff.
func pruneTokens(ts []tokenEvent, cutoff time.Time) []tokenEvent {
	i := 0
	for i < len(ts) && !ts[i].at.After(cutoff) {
		i++
	}
	return ts[i:]
}

func sumTokens(ts []tokenEvent) int {
	n := 0
	for _, e := range ts {
		n += e.n
	}
	return n
}
