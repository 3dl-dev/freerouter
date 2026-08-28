package core_test

// ratelimit_test.go proves per-key RATE LIMITING (RPM/TPM) end-to-end over the REAL core
// handler + linked metering seam (parity epic #10): a key that exceeds its RPM window gets a
// 429 with Retry-After + X-RateLimit-* headers, surfaced from the PRE-FLIGHT rate gate in
// Reserve — so the rate-limited request never egresses, never touches the ledger, and is NEVER
// masked by provider fallback. It also asserts GET /key surfaces the configured rate_limit.
//
// It reuses the fakeProvider / fbEnv / fbCatalog / fbPost / fbBody / fbHandler fixtures from
// fallback_test.go (same package), adding only the rate-limited key via metertest.WithKeyRateLimit.

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// TestRateLimit_ExceedReturns429WithHeadersNoEgress: with RPM=2, the first two chats serve
// (via primary), the third is rate-limited BEFORE any egress — 429 with Retry-After +
// X-RateLimit-* headers, no reservation, no ledger change, and NEVER a fallback to backup.
func TestRateLimit_ExceedReturns429WithHeadersNoEgress(t *testing.T) {
	f := metertest.New(t, metertest.WithKeyRateLimit(2, 0))
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)

	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	// Two requests within the window succeed (served by primary).
	for i := 0; i < 2; i++ {
		resp := fbPost(t, srv, fbBody([]string{primaryVendor, backupVendor}, nil, false, nil))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i+1, resp.StatusCode)
		}
		resp.Body.Close()
	}

	// Snapshot the money/telemetry state after the two admitted requests.
	wantEvents := f.RecordedEventCount()
	wantBal := f.TerminusBalanceMicro(t)
	if wantEvents != 2 {
		t.Fatalf("recorded events after 2 chats = %d, want 2", wantEvents)
	}

	// The THIRD request exceeds RPM=2 → 429, surfaced immediately from the pre-flight gate.
	resp := fbPost(t, srv, fbBody([]string{primaryVendor, backupVendor}, nil, false, nil))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 (rate limited)", resp.StatusCode)
	}

	// Oracle rate-limit headers accompany the 429.
	if got := resp.Header.Get("Retry-After"); got == "" {
		t.Fatal("429 missing Retry-After header")
	}
	if got := resp.Header.Get("X-RateLimit-Limit"); got != "2" {
		t.Fatalf("X-RateLimit-Limit = %q, want \"2\"", got)
	}
	if got := resp.Header.Get("X-RateLimit-Remaining"); got != "0" {
		t.Fatalf("X-RateLimit-Remaining = %q, want \"0\"", got)
	}
	if got := resp.Header.Get("X-RateLimit-Reset"); got == "" {
		t.Fatal("429 missing X-RateLimit-Reset header")
	}

	// NO egress on the 429: primary served exactly the two successes, backup was NEVER reached
	// (the rate-limit 429 is not fallback-masked — it is raised before the candidate loop).
	if primary.callCount() != 2 {
		t.Fatalf("primary calls = %d, want 2 (the 429 egressed nothing)", primary.callCount())
	}
	if backup.callCount() != 0 {
		t.Fatalf("backup calls = %d, want 0 (a 429 must never fall back)", backup.callCount())
	}

	// The ledger is untouched by the 429: no usage event, wallet unchanged.
	if got := f.RecordedEventCount(); got != wantEvents {
		t.Fatalf("recorded events after 429 = %d, want %d (429 records nothing)", got, wantEvents)
	}
	if got := f.TerminusBalanceMicro(t); got != wantBal {
		t.Fatalf("terminus balance after 429 = %d, want %d (429 moved no money)", got, wantBal)
	}
}

// TestKey_RateLimitField_Configured: a key with a configured RPM surfaces it on GET /key as
// the oracle rate_limit {requests, interval} object.
func TestKey_RateLimitField_Configured(t *testing.T) {
	f := metertest.New(t, metertest.WithKeyRateLimit(1000, 0))
	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: f.Meter}))
	defer srv.Close()

	var out struct {
		Data struct {
			RateLimit struct {
				Requests int    `json:"requests"`
				Interval string `json:"interval"`
			} `json:"rate_limit"`
		} `json:"data"`
	}
	getInto(t, srv.URL+"/api/v1/key", metertest.DevKey, &out)
	if out.Data.RateLimit.Requests != 1000 {
		t.Fatalf("/key rate_limit.requests = %d, want 1000 (configured RPM)", out.Data.RateLimit.Requests)
	}
	if out.Data.RateLimit.Interval != "1m" {
		t.Fatalf("/key rate_limit.interval = %q, want \"1m\"", out.Data.RateLimit.Interval)
	}
}

// TestKey_RateLimitField_Unlimited: a key with NO configured rate cap surfaces requests: 0
// (unlimited), still shaped to the oracle rate_limit object.
func TestKey_RateLimitField_Unlimited(t *testing.T) {
	f := metertest.New(t) // default: no rate cap
	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: f.Meter}))
	defer srv.Close()

	var out struct {
		Data struct {
			RateLimit struct {
				Requests int    `json:"requests"`
				Interval string `json:"interval"`
			} `json:"rate_limit"`
		} `json:"data"`
	}
	getInto(t, srv.URL+"/api/v1/key", metertest.DevKey, &out)
	if out.Data.RateLimit.Requests != 0 {
		t.Fatalf("/key rate_limit.requests = %d, want 0 (unlimited)", out.Data.RateLimit.Requests)
	}
}
