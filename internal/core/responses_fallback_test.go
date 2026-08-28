package core_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// responses_fallback_test.go extends fallback_test.go's 6 metering-correctness invariants
// (freerouter-834, O4) onto the NON-STREAM Responses surface, reusing the fallback_test harness
// verbatim (fbEnv/fbCatalog/fbHandler/fakeProvider/goodResp). responses_stream_test.go already
// covers invariant #6 (the stream-cutoff commit point: TestResponsesStream_FallbackBeforeContent
// / TestResponsesStream_CommittedAfterContent_NoDoubleCharge) for the STREAMING Responses path;
// this file covers the remaining invariants — #1/#3 (exactly one settle, against the endpoint
// that actually served), #2 (full release on exhaustion), and #4 (402 never masked) — for the
// NON-STREAM Responses encoder, proving routeMetered's fallback loop is byte-identical across
// all three surfaces (chat / legacy / responses) by construction, not by re-implementation.

// TestResponsesFallback_PrimaryFails_SettlesBackup: primary 429s, backup serves — exactly ONE
// ledger debit, at BACKUP's price, tagged with backup's vendor (invariants #1/#3), on the
// Responses `response` envelope.
func TestResponsesFallback_PrimaryFails_SettlesBackup(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor,
		chatErr: adapter.NewProviderError(primaryVendor, http.StatusTooManyRequests, errors.New("rate limited"))}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)

	start := f.TerminusBalanceMicro(t)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	body := `{"model":"` + fbModel + `","input":"hello nested metered world","provider":{"order":["` +
		primaryVendor + `","` + backupVendor + `"]}}`
	resp := responsesPost(t, srv, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (backup served)", resp.StatusCode)
	}
	if primary.callCount() != 1 || backup.callCount() != 1 {
		t.Fatalf("calls: primary=%d backup=%d, want 1/1 (primary tried then backup served)", primary.callCount(), backup.callCount())
	}
	events := f.Runtime.RecordedEvents()
	if len(events) != 1 {
		t.Fatalf("recorded events = %d, want exactly 1 (no double-charge)", len(events))
	}
	if events[0].Provider != backupVendor {
		t.Fatalf("settled provider = %q, want %q (the endpoint that served)", events[0].Provider, backupVendor)
	}
	wantCost := costUSD(backupPrice)
	if events[0].CostUSD != wantCost {
		t.Fatalf("settled cost = %v, want %v (backup composite price)", events[0].CostUSD, wantCost)
	}
	wantMicro := int64(wantCost * 1_000_000)
	if got := start - f.TerminusBalanceMicro(t); got != wantMicro {
		t.Fatalf("wallet delta = %d micro, want %d (exactly one settle at backup price)", got, wantMicro)
	}
}

// TestResponsesFallback_AllFail_FullReleaseNoLeak: every candidate fails — a 502, NOTHING
// metered, and the wallet is byte-for-byte its pre-request balance (invariant #2), on the
// Responses surface.
func TestResponsesFallback_AllFail_FullReleaseNoLeak(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatErr: adapter.NewProviderError(primaryVendor, 429, errors.New("rate limited"))}
	backup := &fakeProvider{vendor: backupVendor, chatErr: adapter.NewProviderError(backupVendor, 500, errors.New("server error"))}
	cat := fbCatalog(t, primary, backup)

	start := f.TerminusBalanceMicro(t)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	body := `{"model":"` + fbModel + `","input":"hello nested metered world","provider":{"order":["` +
		primaryVendor + `","` + backupVendor + `"]}}`
	resp := responsesPost(t, srv, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (all providers failed)", resp.StatusCode)
	}
	if primary.callCount() != 1 || backup.callCount() != 1 {
		t.Fatalf("calls: primary=%d backup=%d, want 1/1 (both tried)", primary.callCount(), backup.callCount())
	}
	if n := len(f.Runtime.RecordedEvents()); n != 0 {
		t.Fatalf("recorded events = %d, want 0 (nothing served)", n)
	}
	if end := f.TerminusBalanceMicro(t); end != start {
		t.Fatalf("wallet = %d, want %d (full release, no leak)", end, start)
	}
}

// TestResponsesFallback_402NeverMasked: a wallet too small to reserve returns 402 BEFORE the
// fallback loop — NO candidate is ever egressed, even though fallbacks exist, and nothing is
// metered (invariant #4), on the Responses surface.
func TestResponsesFallback_402NeverMasked(t *testing.T) {
	f := metertest.New(t, metertest.WithRootBalanceMicro(10)) // below even a few-word estimate
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)

	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	body := `{"model":"` + fbModel + `","input":"hello nested metered world","provider":{"order":["` +
		primaryVendor + `","` + backupVendor + `"]}}`
	resp := responsesPost(t, srv, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402 (depleted, surfaced immediately)", resp.StatusCode)
	}
	if primary.callCount() != 0 || backup.callCount() != 0 {
		t.Fatalf("calls: primary=%d backup=%d, want 0/0 (402 before any egress)", primary.callCount(), backup.callCount())
	}
	if n := len(f.Runtime.RecordedEvents()); n != 0 {
		t.Fatalf("recorded events = %d, want 0", n)
	}
}
