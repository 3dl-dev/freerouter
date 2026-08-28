package ratelimit

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// clock is a mutable test clock so window expiry is exercised deterministically.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// TestRPM_NthPassesNplusOneLimited: with RPM=N, exactly N requests pass in the window and
// the (N+1)th is limited with a Retry-After hint.
func TestRPM_NthPassesNplusOneLimited(t *testing.T) {
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	l := NewWithClock(c.now)
	const N = 5
	lim := Limit{RPM: N}

	for i := 0; i < N; i++ {
		d := l.Admit("k", lim)
		if !d.Allowed {
			t.Fatalf("request %d/%d denied, want allowed", i+1, N)
		}
		wantRemaining := N - (i + 1)
		if d.Remaining != wantRemaining {
			t.Fatalf("request %d remaining = %d, want %d", i+1, d.Remaining, wantRemaining)
		}
		if d.Limit != N {
			t.Fatalf("Limit = %d, want %d", d.Limit, N)
		}
	}

	d := l.Admit("k", lim)
	if d.Allowed {
		t.Fatal("request N+1 allowed, want limited")
	}
	if d.Remaining != 0 {
		t.Fatalf("limited Remaining = %d, want 0", d.Remaining)
	}
	if d.RetryAfter <= 0 || d.RetryAfter > Window {
		t.Fatalf("RetryAfter = %v, want in (0, %v]", d.RetryAfter, Window)
	}
}

// TestWindowResets: after the window fully passes, the counter drains and requests pass again.
func TestWindowResets(t *testing.T) {
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	l := NewWithClock(c.now)
	lim := Limit{RPM: 2}

	if !l.Admit("k", lim).Allowed || !l.Admit("k", lim).Allowed {
		t.Fatal("first two requests should pass")
	}
	if l.Admit("k", lim).Allowed {
		t.Fatal("third request within window should be limited")
	}

	// Advance past the window; the earlier requests age out.
	c.advance(Window + time.Second)
	if !l.Admit("k", lim).Allowed {
		t.Fatal("request after window reset should pass")
	}
	if !l.Admit("k", lim).Allowed {
		t.Fatal("second request after reset should pass")
	}
	if l.Admit("k", lim).Allowed {
		t.Fatal("third request after reset should be limited again")
	}
}

// TestPartialWindowSlide: a sliding (not fixed) window frees a single slot when only the
// oldest request ages out.
func TestPartialWindowSlide(t *testing.T) {
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	l := NewWithClock(c.now)
	lim := Limit{RPM: 2}

	l.Admit("k", lim)           // t0
	c.advance(30 * time.Second) // t0+30s
	l.Admit("k", lim)           // second slot
	if l.Admit("k", lim).Allowed {
		t.Fatal("both slots full, should be limited")
	}
	// Advance so only the FIRST request (t0) ages out, freeing exactly one slot.
	c.advance(31 * time.Second) // now t0+61s: first expired, second (t0+30s) still in window
	if !l.Admit("k", lim).Allowed {
		t.Fatal("one slot should have freed as the oldest request aged out")
	}
	if l.Admit("k", lim).Allowed {
		t.Fatal("window full again, should be limited")
	}
}

// TestUnlimitedNeverLimits: an unset (zero) limit never limits, records nothing.
func TestUnlimitedNeverLimits(t *testing.T) {
	l := New()
	for i := 0; i < 10_000; i++ {
		d := l.Admit("k", Limit{})
		if !d.Allowed {
			t.Fatalf("unlimited key denied at request %d", i)
		}
	}
}

// TestPerKeyIsolation: one key's exhaustion does not affect another key.
func TestPerKeyIsolation(t *testing.T) {
	l := New()
	lim := Limit{RPM: 1}
	if !l.Admit("a", lim).Allowed {
		t.Fatal("a first request should pass")
	}
	if l.Admit("a", lim).Allowed {
		t.Fatal("a second request should be limited")
	}
	if !l.Admit("b", lim).Allowed {
		t.Fatal("b should be unaffected by a's exhaustion")
	}
}

// TestTPM_GatesOnRecordedTokens: with TPM set, once recorded tokens meet the cap the next
// request is limited; after the window passes it admits again.
func TestTPM_GatesOnRecordedTokens(t *testing.T) {
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	l := NewWithClock(c.now)
	lim := Limit{TPM: 1000}

	// Under the cap: admits, then we record consumption.
	if !l.Admit("k", lim).Allowed {
		t.Fatal("first request under TPM should pass")
	}
	l.RecordTokens("k", 600)
	if !l.Admit("k", lim).Allowed {
		t.Fatal("second request still under TPM (600 < 1000) should pass")
	}
	l.RecordTokens("k", 600) // total 1200 >= 1000
	d := l.Admit("k", lim)
	if d.Allowed {
		t.Fatal("request after exceeding TPM should be limited")
	}
	if d.RetryAfter <= 0 {
		t.Fatalf("TPM-limited RetryAfter = %v, want > 0", d.RetryAfter)
	}

	// Window passes: token events age out, admits again.
	c.advance(Window + time.Second)
	if !l.Admit("k", lim).Allowed {
		t.Fatal("request after TPM window reset should pass")
	}
}

// TestConcurrentRaceClean hammers Admit + RecordTokens from many goroutines under -race and
// asserts admissions never exceed the RPM cap within a single (frozen-clock) window.
func TestConcurrentRaceClean(t *testing.T) {
	c := &clock{t: time.Unix(1_700_000_000, 0)} // frozen: the whole test is one window
	l := NewWithClock(c.now)
	const rpm = 100
	lim := Limit{RPM: rpm, TPM: 1_000_000}

	var admitted int64
	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if l.Admit("shared", lim).Allowed {
					atomic.AddInt64(&admitted, 1)
					l.RecordTokens("shared", 1)
				}
			}
		}()
	}
	wg.Wait()

	if got := atomic.LoadInt64(&admitted); got != rpm {
		t.Fatalf("admitted = %d within one window, want exactly %d (no over-admit, no under-admit)", got, rpm)
	}
}

// TestManyKeysConcurrent exercises distinct keys concurrently (map-growth race surface).
func TestManyKeysConcurrent(t *testing.T) {
	l := New()
	var wg sync.WaitGroup
	for g := 0; g < 50; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			key := fmt.Sprintf("key-%d", id)
			for i := 0; i < 20; i++ {
				l.Admit(key, Limit{RPM: 10})
				l.RecordTokens(key, 5)
			}
		}(g)
	}
	wg.Wait()
}
