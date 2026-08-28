// Package health is freerouter's in-process, per-endpoint OBSERVABILITY store: rolling
// latency / throughput / success metrics and a recent-outage window, keyed by a catalog
// Endpoint.Key (vendor|modelID). It powers the resolver's throughput/latency sort, the
// default load-balance's <30s-outage avoidance, and the /models/:a/:s/endpoints telemetry
// facets (OpenRouter-parity epic #3).
//
// BOUNDARY — this is NOT the ledger. It measures how endpoints PERFORM; it never records
// who is billed, how much remains, or what was charged. It is deliberately kept out of the
// money path: a store failure must never fail a request, and the numbers here are lossy by
// design. Because it holds no money and no tenancy, it stays in freerouter's product tree
// (catalog/), never in metering/ (which is extraction-clean).
//
// RESTART-RESET: the store is purely in-memory (a bounded ring buffer per endpoint). A
// process restart zeroes all history — uptime/latency/throughput read as "unknown" (nil)
// until fresh samples accumulate, and the resolver's sort treats an unknown endpoint as
// tail (resolve.go). A durable metrics store is a later refinement; observability, not the
// ledger, is what is lost on restart, so this is a safe simplification.
//
// CONCURRENCY: every endpoint's ring is guarded by the store's single mutex. Record (hot,
// one per metered attempt) and Snapshot (cold, the refresh loop + the endpoints API) are
// both safe under -race. The critical section is tiny (a ring write, or a bounded copy),
// so contention on the metered path is negligible.
package health

import (
	"math"
	"sort"
	"sync"
	"time"
)

const (
	// DefaultWindow is how many recent attempts per endpoint the ring retains. Rolling by
	// construction: the N+1th attempt overwrites the oldest. 128 keeps stats responsive
	// while bounding memory to a few KB per endpoint.
	DefaultWindow = 128
	// DefaultOutageThreshold is how many CONSECUTIVE failures stamp an outage on an endpoint.
	// One transient error is noise; a run of them is an outage the default load-balance avoids
	// for OutageWindow (resolve.go).
	DefaultOutageThreshold = 2
)

// Outcome is one measured metered attempt against an endpoint. It is pure observability —
// it carries no cost, tenant, or balance. Latency is wall time to first token (streaming) or
// to the full response (buffered); Duration is the generation span used to derive throughput.
type Outcome struct {
	Success      bool          // did the provider round-trip succeed (produce a usable response/stream)
	Latency      time.Duration // time to first token / to completion
	OutputTokens int           // provider-reported completion tokens (for throughput)
	Duration     time.Duration // total generation span (for throughput = tokens/sec)
}

// Percentiles is a p50/p75/p90/p99 summary over a sample set (nearest-rank). It mirrors the
// oracle PercentileStats shape the endpoints API emits for latency/throughput.
type Percentiles struct {
	P50 float64
	P75 float64
	P90 float64
	P99 float64
}

// Snapshot is a point-in-time read of one endpoint's rolling metrics. Every pointer is nil
// when there is no data for that dimension (never fabricated): the resolver treats nil as
// "unknown" (tail on sort), and the endpoints API emits JSON null (oracle-legal). LastOutage
// is the zero time when the endpoint has never been outaged.
type Snapshot struct {
	ThroughputTPS *float64     // median tokens/sec (resolver throughput sort)
	LatencyP50MS  *float64     // median latency ms (resolver latency sort)
	UptimePct     *float64     // successes / attempts * 100 over the window
	Latency       *Percentiles // full latency percentiles (endpoints API latency_last_30m)
	Throughput    *Percentiles // full throughput percentiles (endpoints API throughput_last_30m)
	LastOutage    time.Time    // when the last outage was stamped (zero = never)
}

// sample is one retained attempt. latencyMS/tps are set only for a timed success.
type sample struct {
	valid   bool
	success bool
	latency float64 // ms; 0 when unmeasured
	tps     float64 // tokens/sec; 0 when unmeasured
}

// endpointMetrics is one endpoint's rolling ring plus its outage bookkeeping.
type endpointMetrics struct {
	ring       []sample
	next       int
	consecFail int
	lastOutage time.Time
}

// Store holds rolling per-endpoint metrics. Construct with NewStore; the zero value is not
// usable (call NewStore so the window/clock are set).
type Store struct {
	mu              sync.Mutex
	m               map[string]*endpointMetrics
	window          int
	outageThreshold int
	now             func() time.Time
}

// Option configures a Store.
type Option func(*Store)

// WithWindow sets the ring size (samples retained per endpoint). Values < 1 are ignored.
func WithWindow(n int) Option {
	return func(s *Store) {
		if n >= 1 {
			s.window = n
		}
	}
}

// WithOutageThreshold sets how many consecutive failures stamp an outage. Values < 1 ignored.
func WithOutageThreshold(n int) Option {
	return func(s *Store) {
		if n >= 1 {
			s.outageThreshold = n
		}
	}
}

// WithClock injects the clock used to stamp outages (tests pin it for determinism).
func WithClock(now func() time.Time) Option {
	return func(s *Store) {
		if now != nil {
			s.now = now
		}
	}
}

// NewStore builds an empty metrics store.
func NewStore(opts ...Option) *Store {
	s := &Store{
		m:               make(map[string]*endpointMetrics),
		window:          DefaultWindow,
		outageThreshold: DefaultOutageThreshold,
		now:             time.Now,
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Record ingests one attempt's outcome for the given endpoint key. It is nil-safe and
// key-safe: a nil store or an empty key is a no-op, so the metered path can call it
// unconditionally and a mis-wired store never fails a request. It never returns an error and
// never panics — a metrics-store fault is swallowed, exactly like SafeMeter on the money path.
func (s *Store) Record(key string, o Outcome) {
	if s == nil || key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	em := s.m[key]
	if em == nil {
		em = &endpointMetrics{ring: make([]sample, s.window)}
		s.m[key] = em
	}
	sm := sample{valid: true, success: o.Success}
	if o.Success {
		if o.Latency > 0 {
			sm.latency = float64(o.Latency) / float64(time.Millisecond)
		}
		if o.Duration > 0 && o.OutputTokens > 0 {
			sm.tps = float64(o.OutputTokens) / o.Duration.Seconds()
		}
		em.consecFail = 0
	} else {
		em.consecFail++
		if em.consecFail >= s.outageThreshold {
			em.lastOutage = s.now()
		}
	}
	em.ring[em.next] = sm
	em.next = (em.next + 1) % s.window
}

// Snapshot returns the current rolling metrics for an endpoint key, or ok=false when the key
// has no recorded attempts yet (so the caller leaves Health nil / emits null rather than
// fabricating a zero). Nil-safe: a nil store reports ok=false.
func (s *Store) Snapshot(key string) (Snapshot, bool) {
	if s == nil || key == "" {
		return Snapshot{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	em := s.m[key]
	if em == nil {
		return Snapshot{}, false
	}

	var lats, tpss []float64
	total, ok := 0, 0
	for _, sm := range em.ring {
		if !sm.valid {
			continue
		}
		total++
		if sm.success {
			ok++
		}
		if sm.success && sm.latency > 0 {
			lats = append(lats, sm.latency)
		}
		if sm.success && sm.tps > 0 {
			tpss = append(tpss, sm.tps)
		}
	}

	snap := Snapshot{LastOutage: em.lastOutage}
	if total == 0 {
		// Only outage bookkeeping exists (all attempts were pre-timing failures): still a
		// valid snapshot so the resolver sees LastOutage.
		return snap, true
	}
	up := float64(ok) / float64(total) * 100
	snap.UptimePct = &up
	if len(lats) > 0 {
		p := computePercentiles(lats)
		snap.Latency = &p
		v := p.P50
		snap.LatencyP50MS = &v
	}
	if len(tpss) > 0 {
		p := computePercentiles(tpss)
		snap.Throughput = &p
		v := p.P50
		snap.ThroughputTPS = &v
	}
	return snap, true
}

// computePercentiles returns the nearest-rank p50/p75/p90/p99 of a non-empty sample set.
func computePercentiles(xs []float64) Percentiles {
	sorted := append([]float64(nil), xs...)
	sort.Float64s(sorted)
	return Percentiles{
		P50: nearestRank(sorted, 50),
		P75: nearestRank(sorted, 75),
		P90: nearestRank(sorted, 90),
		P99: nearestRank(sorted, 99),
	}
}

// nearestRank returns the p-th percentile (0<p<=100) of a sorted, non-empty slice.
func nearestRank(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(p/100*float64(len(sorted)))) - 1
	if rank < 0 {
		rank = 0
	}
	if rank >= len(sorted) {
		rank = len(sorted) - 1
	}
	return sorted[rank]
}
