package health

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// TestRecordSnapshot_RollingStats records a mix of timed successes and asserts uptime,
// median latency, and median throughput are derived correctly from the ring.
func TestRecordSnapshot_RollingStats(t *testing.T) {
	s := NewStore()
	key := "vendor|author/model"

	// Three successes at latencies 10/20/30 ms; tokens/duration give tps 100/200/300.
	s.Record(key, Outcome{Success: true, Latency: 10 * time.Millisecond, OutputTokens: 100, Duration: time.Second})
	s.Record(key, Outcome{Success: true, Latency: 20 * time.Millisecond, OutputTokens: 200, Duration: time.Second})
	s.Record(key, Outcome{Success: true, Latency: 30 * time.Millisecond, OutputTokens: 300, Duration: time.Second})

	snap, ok := s.Snapshot(key)
	if !ok {
		t.Fatal("snapshot not found after recording")
	}
	if snap.UptimePct == nil || *snap.UptimePct != 100 {
		t.Fatalf("uptime = %v, want 100 (all success)", snap.UptimePct)
	}
	if snap.LatencyP50MS == nil || *snap.LatencyP50MS != 20 {
		t.Fatalf("latency p50 = %v, want 20ms (median of 10/20/30)", snap.LatencyP50MS)
	}
	if snap.ThroughputTPS == nil || *snap.ThroughputTPS != 200 {
		t.Fatalf("throughput p50 = %v, want 200 tps (median of 100/200/300)", snap.ThroughputTPS)
	}
	if snap.Latency == nil || snap.Latency.P50 != 20 || snap.Latency.P90 != 30 {
		t.Fatalf("latency percentiles = %+v, want p50=20 p90=30", snap.Latency)
	}
	if snap.Throughput == nil || snap.Throughput.P50 != 200 {
		t.Fatalf("throughput percentiles = %+v, want p50=200", snap.Throughput)
	}
}

// TestUptime_MixedSuccessFailure asserts uptime is successes/attempts*100 over the window,
// and that failures without timing still count toward attempts.
func TestUptime_MixedSuccessFailure(t *testing.T) {
	s := NewStore(WithOutageThreshold(100)) // high threshold: don't stamp outages here
	key := "v|m"
	// 3 success, 1 failure → 75% uptime.
	s.Record(key, Outcome{Success: true, Latency: 5 * time.Millisecond, OutputTokens: 10, Duration: time.Second})
	s.Record(key, Outcome{Success: true, Latency: 5 * time.Millisecond, OutputTokens: 10, Duration: time.Second})
	s.Record(key, Outcome{Success: true, Latency: 5 * time.Millisecond, OutputTokens: 10, Duration: time.Second})
	s.Record(key, Outcome{Success: false})

	snap, _ := s.Snapshot(key)
	if snap.UptimePct == nil || *snap.UptimePct != 75 {
		t.Fatalf("uptime = %v, want 75", snap.UptimePct)
	}
}

// TestOutageWindow_StampedOnConsecutiveFailures asserts an outage is stamped only after the
// threshold of consecutive failures, and that a success resets the consecutive counter.
func TestOutageWindow_StampedOnConsecutiveFailures(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := NewStore(WithOutageThreshold(2), WithClock(func() time.Time { return now }))
	key := "v|m"

	s.Record(key, Outcome{Success: false}) // 1 consecutive — below threshold
	snap, _ := s.Snapshot(key)
	if !snap.LastOutage.IsZero() {
		t.Fatalf("outage stamped after 1 failure, want none (threshold 2)")
	}

	s.Record(key, Outcome{Success: false}) // 2 consecutive — stamps outage
	snap, _ = s.Snapshot(key)
	if !snap.LastOutage.Equal(now) {
		t.Fatalf("outage = %v, want %v (stamped at threshold)", snap.LastOutage, now)
	}

	// A success resets the consecutive counter: a lone later failure must not re-stamp.
	later := now.Add(time.Minute)
	s = NewStore(WithOutageThreshold(2), WithClock(func() time.Time { return later }))
	s.Record(key, Outcome{Success: false})
	s.Record(key, Outcome{Success: true, Latency: time.Millisecond, OutputTokens: 1, Duration: time.Second})
	s.Record(key, Outcome{Success: false})
	snap, _ = s.Snapshot(key)
	if !snap.LastOutage.IsZero() {
		t.Fatalf("outage stamped despite a success resetting the run, want none")
	}
}

// TestUnknownKey reports ok=false so callers leave Health nil rather than fabricating zeros.
func TestUnknownKey(t *testing.T) {
	s := NewStore()
	if _, ok := s.Snapshot("never|recorded"); ok {
		t.Fatal("snapshot ok=true for an unrecorded key, want false")
	}
}

// TestNilSafe: a nil store is a no-op on Record and reports ok=false on Snapshot, so the
// metered path may call it unconditionally.
func TestNilSafe(t *testing.T) {
	var s *Store
	s.Record("v|m", Outcome{Success: true}) // must not panic
	if _, ok := s.Snapshot("v|m"); ok {
		t.Fatal("nil store Snapshot ok=true, want false")
	}
}

// TestRingRollsOver: the window bounds retained samples; only the most recent WithWindow(n)
// attempts contribute to stats.
func TestRingRollsOver(t *testing.T) {
	s := NewStore(WithWindow(4), WithOutageThreshold(100))
	key := "v|m"
	// 4 failures then 4 successes: the ring holds only the last 4 (all success) → 100% uptime.
	for i := 0; i < 4; i++ {
		s.Record(key, Outcome{Success: false})
	}
	for i := 0; i < 4; i++ {
		s.Record(key, Outcome{Success: true, Latency: 10 * time.Millisecond, OutputTokens: 10, Duration: time.Second})
	}
	snap, _ := s.Snapshot(key)
	if snap.UptimePct == nil || *snap.UptimePct != 100 {
		t.Fatalf("uptime = %v, want 100 (window rolled past the failures)", snap.UptimePct)
	}
}

// TestConcurrentRecordRead is the -race guard: many goroutines Record while others Snapshot
// the same and different keys. It must be race-clean and never panic.
func TestConcurrentRecordRead(t *testing.T) {
	s := NewStore(WithWindow(64))
	const goroutines = 16
	const iters = 500
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			key := fmt.Sprintf("vendor%d|model", g%4)
			for i := 0; i < iters; i++ {
				if i%5 == 0 {
					s.Record(key, Outcome{Success: false})
				} else {
					s.Record(key, Outcome{Success: true, Latency: time.Duration(i) * time.Microsecond, OutputTokens: i, Duration: time.Millisecond})
				}
				_, _ = s.Snapshot(key)
			}
		}(g)
	}
	wg.Wait()

	// After the storm every key has data and a legal uptime in [0,100].
	for g := 0; g < 4; g++ {
		snap, ok := s.Snapshot(fmt.Sprintf("vendor%d|model", g))
		if !ok {
			t.Fatalf("key %d missing after concurrent load", g)
		}
		if snap.UptimePct != nil && (*snap.UptimePct < 0 || *snap.UptimePct > 100) {
			t.Fatalf("uptime out of range: %v", *snap.UptimePct)
		}
	}
}

// TestPercentilesNearestRank exercises the nearest-rank percentile on a known set.
func TestPercentilesNearestRank(t *testing.T) {
	p := computePercentiles([]float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10})
	if p.P50 != 5 {
		t.Fatalf("p50 = %v, want 5", p.P50)
	}
	if p.P90 != 9 {
		t.Fatalf("p90 = %v, want 9", p.P90)
	}
	if p.P99 != 10 {
		t.Fatalf("p99 = %v, want 10", p.P99)
	}
}
