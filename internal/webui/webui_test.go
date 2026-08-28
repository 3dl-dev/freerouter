package webui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// stubAPI is a minimal http.Handler standing in for the gateway's real API handler, so the
// test can assert Composite routes to IT (not the SPA fallback) for API paths.
func stubAPI() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Stub-Api", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("api:" + r.URL.Path))
	})
}

// newDist builds a temp dist dir with an index.html and one real static asset, mirroring a
// vite build output closely enough to exercise Composite's real-asset vs fallback branches.
func newDist(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>spa</html>"), 0o644); err != nil {
		t.Fatalf("write index.html: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o755); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "assets", "app.js"), []byte("console.log('app')"), 0o644); err != nil {
		t.Fatalf("write asset: %v", err)
	}
	return dir
}

// req drives Composite with an explicit method + Accept, the two signals it routes on.
func req(t *testing.T, h http.Handler, method, path, accept string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, nil)
	if accept != "" {
		r.Header.Set("Accept", accept)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// browserGet mimics a browser NAVIGATION (GET that accepts text/html).
func browserGet(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	return req(t, h, http.MethodGet, path, "text/html,application/xhtml+xml")
}

func TestComposite_BrowserRootServesIndex(t *testing.T) {
	rec := browserGet(t, Composite(stubAPI(), newDist(t)), "/")
	if got := rec.Body.String(); got != "<html>spa</html>" {
		t.Fatalf("body = %q, want index.html content", got)
	}
}

func TestComposite_BrowserDeepLinkFallsBackToIndex(t *testing.T) {
	// A browser deep-link to a client route (no matching asset) renders the SPA entrypoint.
	rec := browserGet(t, Composite(stubAPI(), newDist(t)), "/catalog/some-model")
	if rec.Header().Get("X-Stub-Api") != "" {
		t.Fatalf("browser deep-link reached the API (%q); want the SPA fallback", rec.Header().Get("X-Stub-Api"))
	}
	if got := rec.Body.String(); got != "<html>spa</html>" {
		t.Fatalf("body = %q, want index.html fallback", got)
	}
}

func TestComposite_RealAssetServesItself(t *testing.T) {
	// An asset is served regardless of Accept (a browser requests JS with a non-HTML Accept).
	rec := req(t, Composite(stubAPI(), newDist(t)), http.MethodGet, "/assets/app.js", "*/*")
	if got := rec.Body.String(); got != "console.log('app')" {
		t.Fatalf("body = %q, want real asset content", got)
	}
}

// TestComposite_OpenAISurfaceReachesAPI is the regression guard for the FC1-surfaced bug: an
// OpenAI client (non-HTML Accept) must reach the API on EVERY route form — /v1/…, /api/v1/…,
// and the bare routes — not get the SPA. Also covers non-GET methods and streams.
func TestComposite_OpenAISurfaceReachesAPI(t *testing.T) {
	h := Composite(stubAPI(), newDist(t))
	cases := []struct{ method, path, accept string }{
		{http.MethodGet, "/health", ""},
		{http.MethodGet, "/healthz", "*/*"},
		{http.MethodGet, "/v1/models", "application/json"},
		{http.MethodGet, "/models", "application/json"},
		{http.MethodGet, "/api/v1/credits", "application/json"},
		{http.MethodPost, "/v1/chat/completions", "application/json"},
		{http.MethodPost, "/chat/completions", "text/event-stream"},
		{http.MethodPost, "/responses", "application/json"},
		{http.MethodPost, "/api/v1/embeddings", "application/json"},
	}
	for _, c := range cases {
		rec := req(t, h, c.method, c.path, c.accept)
		if rec.Header().Get("X-Stub-Api") != c.path {
			t.Fatalf("%s %s (Accept %q): reached %q, want the API to handle %q",
				c.method, c.path, c.accept, rec.Header().Get("X-Stub-Api"), c.path)
		}
	}
}

func TestHasDist_TrueWhenIndexHTMLPresent(t *testing.T) {
	dir := newDist(t)
	if !HasDist(dir) {
		t.Fatalf("HasDist(%s) = false, want true (index.html present)", dir)
	}
}

func TestHasDist_FalseWhenDirAbsent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "does-not-exist")
	if HasDist(dir) {
		t.Fatalf("HasDist(%s) = true, want false (dir does not exist)", dir)
	}
}

func TestHasDist_FalseWhenDirEmpty(t *testing.T) {
	dir := t.TempDir()
	if HasDist(dir) {
		t.Fatalf("HasDist(%s) = true, want false (dir has no index.html)", dir)
	}
}

// TestAPIOnlyDegrade proves the absent-dist-dir path an API-only prod binary takes: when
// HasDist reports false, a caller (cmd/freerouter) skips Composite entirely and serves the
// API handler directly — no SPA fallback, no accidental masking of API routes.
func TestAPIOnlyDegrade(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	api := stubAPI()
	var handler http.Handler = api
	if HasDist(dir) {
		handler = Composite(api, dir)
	}
	rec := req(t, handler, http.MethodGet, "/anything", "text/html")
	if rec.Header().Get("X-Stub-Api") != "/anything" {
		t.Fatalf("API-only degrade: request did not reach the API handler directly")
	}
}
