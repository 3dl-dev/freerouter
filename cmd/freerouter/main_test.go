package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func stubAPIHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Stub-Api", r.URL.Path)
		w.WriteHeader(http.StatusOK)
	})
}

// TestResolveHandler_MountsCompositeWhenDistPresent asserts that a dist dir with a real
// index.html gets wrapped by webui.Composite — proving cmd/freerouter wires the SPA in
// front of the API exactly like cmd/e2egateway does, without booting a full gateway.
func TestResolveHandler_MountsCompositeWhenDistPresent(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>spa</html>"), 0o644); err != nil {
		t.Fatalf("write index.html: %v", err)
	}

	h := resolveHandler(stubAPIHandler(), dir)

	// A browser navigation (GET that accepts text/html) with no matching asset renders the SPA.
	req := httptest.NewRequest(http.MethodGet, "/some/client/route", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Header().Get("X-Stub-Api") != "" {
		t.Fatalf("expected the SPA fallback to serve a client route, not the API stub")
	}
	if got := rec.Body.String(); got != "<html>spa</html>" {
		t.Fatalf("body = %q, want index.html content (SPA composite mounted)", got)
	}
}

// TestResolveHandler_DegradesToAPIOnlyWhenDistAbsent is the prod degrade-clean path: with
// no dist dir (e.g. FREEROUTER_DIST_DIR unset and /web absent, as any non-Docker invocation
// gets today), requests must reach the API handler directly with no SPA fallback involved.
func TestResolveHandler_DegradesToAPIOnlyWhenDistAbsent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "does-not-exist")

	h := resolveHandler(stubAPIHandler(), dir)

	req := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Header().Get("X-Stub-Api") != "/v1/chat/completions" {
		t.Fatalf("API-only degrade: request did not reach the API handler directly (header = %q)", rec.Header().Get("X-Stub-Api"))
	}
}

// TestDistDir_DefaultsToWeb asserts the default (no FREEROUTER_DIST_DIR set) resolves to
// /web — where the Dockerfile's node build stage stages web/dist in the runtime image.
func TestDistDir_DefaultsToWeb(t *testing.T) {
	t.Setenv("FREEROUTER_DIST_DIR", "")
	if got := distDir(); got != defaultDistDir {
		t.Fatalf("distDir() = %q, want default %q", got, defaultDistDir)
	}
}

// TestDistDir_HonorsEnvOverride asserts FREEROUTER_DIST_DIR overrides the default.
func TestDistDir_HonorsEnvOverride(t *testing.T) {
	t.Setenv("FREEROUTER_DIST_DIR", "/custom/dist")
	if got := distDir(); got != "/custom/dist" {
		t.Fatalf("distDir() = %q, want /custom/dist", got)
	}
}
