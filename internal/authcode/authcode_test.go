package authcode

import (
	"sync"
	"testing"
	"time"
)

// TestIssueConsumeRoundTrip: an issued code consumes back exactly the pending binding it carried.
func TestIssueConsumeRoundTrip(t *testing.T) {
	s := NewStore()
	code, createdAt, err := s.Issue("chal-abc", "S256", "dev-1", "team-a", 50)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if code == "" || createdAt.IsZero() {
		t.Fatalf("issue returned empty code/time: %q %v", code, createdAt)
	}
	p, ok := s.Consume(code)
	if !ok {
		t.Fatalf("consume of a fresh code failed")
	}
	if p.Challenge != "chal-abc" || p.Method != "S256" || p.AccountID != "dev-1" ||
		p.ParentAccountID != "team-a" || p.LimitUSD != 50 {
		t.Fatalf("consumed binding mismatch: %+v", p)
	}
}

// TestSingleUse: a code is spent on the first consume; a second consume is not-found (replay).
func TestSingleUse(t *testing.T) {
	s := NewStore()
	code, _, _ := s.Issue("c", "plain", "acct", "", 0)
	if _, ok := s.Consume(code); !ok {
		t.Fatalf("first consume failed")
	}
	if _, ok := s.Consume(code); ok {
		t.Fatalf("second consume of a spent code succeeded — single-use violated")
	}
}

// TestUnknownCode: an unknown code is not-found.
func TestUnknownCode(t *testing.T) {
	s := NewStore()
	if _, ok := s.Consume("nope"); ok {
		t.Fatalf("consume of an unknown code succeeded")
	}
}

// TestExpiry: a code past its TTL is rejected (and evicted), using an injected clock.
func TestExpiry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	clock := func() time.Time { return now }
	s := NewStoreWithClock(time.Minute, clock)

	code, _, _ := s.Issue("c", "S256", "acct", "", 0)
	// Advance past the TTL.
	now = now.Add(time.Minute + time.Second)
	if _, ok := s.Consume(code); ok {
		t.Fatalf("consume of an expired code succeeded")
	}
	// Just-before-expiry is still valid (fresh issue, clock reset just under TTL).
	now = time.Unix(1_700_000_000, 0)
	code2, _, _ := s.Issue("c2", "S256", "acct", "", 0)
	now = now.Add(time.Minute - time.Second)
	if _, ok := s.Consume(code2); !ok {
		t.Fatalf("consume just before expiry failed")
	}
}

// TestConcurrentIssueConsume exercises the store under -race: many goroutines issue + consume.
func TestConcurrentIssueConsume(t *testing.T) {
	s := NewStore()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _, err := s.Issue("c", "S256", "acct", "", 0)
			if err != nil {
				t.Errorf("issue: %v", err)
				return
			}
			if _, ok := s.Consume(code); !ok {
				t.Errorf("consume of own fresh code failed")
			}
		}()
	}
	wg.Wait()
}
