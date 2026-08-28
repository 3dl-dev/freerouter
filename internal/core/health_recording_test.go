package core_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/catalog/health"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// health_recording_test.go proves epic #3 telemetry recording from the metered egress path:
// each attempt's latency/throughput/success is recorded into the health store as a NON-BILLING
// side-effect. It reuses the fallback fixtures (fakeProvider/fbEnv/fbCatalog/fbBody/fbPost) and
// asserts the 6 metering invariants are UNDISTURBED (recording never changes the ledger).

// fbHandlerHealth builds the metered handler with a telemetry store wired.
func fbHandlerHealth(f *metertest.Fixture, cat *catalog.Catalog, store *health.Store) http.Handler {
	return core.NewHandler(core.Config{
		Meter:   f.Meter,
		Catalog: cat,
		Health:  store,
		Now:     func() time.Time { return time.Unix(1700000000, 0) },
		NewID:   func() string { return "chatcmpl-test" },
	})
}

// TestHealthRecording_SuccessPopulatesEndpoint: after N successful metered chats through the
// primary, the store shows 100% uptime with measured latency + throughput for that endpoint —
// and the ledger recorded EXACTLY N settles (recording did not perturb billing).
func TestHealthRecording_SuccessPopulatesEndpoint(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)
	store := health.NewStore()

	srv := httptest.NewServer(fbHandlerHealth(f, cat, store))
	defer srv.Close()

	const N = 4
	for i := 0; i < N; i++ {
		resp := fbPost(t, srv, fbBody([]string{primaryVendor, backupVendor}, nil, false, nil))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("chat %d status = %d, want 200", i, resp.StatusCode)
		}
		resp.Body.Close()
	}

	key := primaryVendor + "|" + fbModel
	snap, ok := store.Snapshot(key)
	if !ok {
		t.Fatalf("no health recorded for %q after %d chats", key, N)
	}
	if snap.UptimePct == nil || *snap.UptimePct != 100 {
		t.Fatalf("uptime = %v, want 100 (all succeeded)", snap.UptimePct)
	}
	if snap.LatencyP50MS == nil || *snap.LatencyP50MS <= 0 {
		t.Fatalf("latency p50 = %v, want a measured positive value", snap.LatencyP50MS)
	}
	if snap.ThroughputTPS == nil || *snap.ThroughputTPS <= 0 {
		t.Fatalf("throughput = %v, want a measured positive value", snap.ThroughputTPS)
	}
	if snap.Latency == nil || snap.Throughput == nil {
		t.Fatalf("percentile summaries missing: latency=%v throughput=%v", snap.Latency, snap.Throughput)
	}

	// Backup was never reached → no health for it.
	if _, ok := store.Snapshot(backupVendor + "|" + fbModel); ok {
		t.Fatal("backup has health but was never egressed")
	}

	// INVARIANT CHECK: exactly N settles, nothing double-charged by the recording side-effect.
	if n := len(f.Runtime.RecordedEvents()); n != N {
		t.Fatalf("recorded ledger events = %d, want %d (recording must not touch billing)", n, N)
	}

	// RefreshHealth folds the measured throughput onto the catalog endpoint (the resolver input).
	cat.RefreshHealth(store)
	eps, _ := cat.Endpoints(fbModel)
	var primaryHealth = false
	for _, ep := range eps {
		if ep.Vendor == primaryVendor && ep.Health.ThroughputTPS != nil {
			primaryHealth = true
		}
	}
	if !primaryHealth {
		t.Fatal("RefreshHealth did not populate the primary endpoint's Health")
	}
}

// TestHealthRecording_FailureRecorded: primary 429s then backup serves. The store records the
// primary's FAILURE (uptime 0, no timing) and the backup's SUCCESS — while the ledger still
// settled exactly once at backup's price (fallback billing unchanged by recording).
func TestHealthRecording_FailureRecorded(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatErr: adapter.NewProviderError(primaryVendor, http.StatusTooManyRequests, errors.New("rate limited"))}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)
	store := health.NewStore()

	srv := httptest.NewServer(fbHandlerHealth(f, cat, store))
	defer srv.Close()

	resp := fbPost(t, srv, fbBody([]string{primaryVendor, backupVendor}, nil, false, nil))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (backup served)", resp.StatusCode)
	}
	resp.Body.Close()

	pSnap, ok := store.Snapshot(primaryVendor + "|" + fbModel)
	if !ok || pSnap.UptimePct == nil || *pSnap.UptimePct != 0 {
		t.Fatalf("primary uptime = %v, want 0 (its attempt failed)", pSnap.UptimePct)
	}
	if pSnap.LatencyP50MS != nil {
		t.Fatalf("primary latency = %v, want nil (a failed attempt has no timing)", pSnap.LatencyP50MS)
	}
	bSnap, ok := store.Snapshot(backupVendor + "|" + fbModel)
	if !ok || bSnap.UptimePct == nil || *bSnap.UptimePct != 100 {
		t.Fatalf("backup uptime = %v, want 100 (it served)", bSnap.UptimePct)
	}

	// Exactly one settle, at the backup that actually served (invariant #1/#3 undisturbed).
	events := f.Runtime.RecordedEvents()
	if len(events) != 1 || events[0].Provider != backupVendor {
		t.Fatalf("settled = %+v, want one event vendor=%q", events, backupVendor)
	}
}

// TestHealthRecording_NilStoreNeverFailsRequest: with NO store wired, the metered path serves
// normally — recording is a swallow-everything side-effect, so an absent (or failed) store can
// never fail a request or alter the settle.
func TestHealthRecording_NilStoreNeverFailsRequest(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary)

	// Health explicitly nil.
	srv := httptest.NewServer(fbHandlerHealth(f, cat, nil))
	defer srv.Close()

	resp := fbPost(t, srv, fbBody([]string{primaryVendor}, nil, false, nil))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (nil store must not fail the request)", resp.StatusCode)
	}
	if n := len(f.Runtime.RecordedEvents()); n != 1 {
		t.Fatalf("events = %d, want 1 (billing unaffected by absent telemetry)", n)
	}
}
