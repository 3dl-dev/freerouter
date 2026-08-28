package core

// branding_test.go proves the config-driven branding surface (freerouter-ad9): the public
// GET /api/v1/branding route returns the GENERIC default when unset, and the CONFIGURED values
// when core.Config.Branding is populated. It is served unauthenticated (public display data)
// and touches no metering — so it is exercised on the bare wire-shape handler (no Meter wired).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// getBranding drives GET /api/v1/branding against the handler and decodes the JSON body.
func getBranding(t *testing.T, h http.Handler) (int, Branding) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/branding", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var b Branding
	if rec.Code == http.StatusOK {
		if err := json.NewDecoder(rec.Body).Decode(&b); err != nil {
			t.Fatalf("decode branding body: %v", err)
		}
	}
	return rec.Code, b
}

// TestBranding_DefaultWhenUnset: an unconfigured gateway (zero-value Branding) serves the
// generic default — name "freerouter", no logo, no accent, no links. This is the OSS-clean
// baseline: the core bakes no operator brand.
func TestBranding_DefaultWhenUnset(t *testing.T) {
	h := NewHandler(Config{}) // no Branding set

	code, b := getBranding(t, h)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/branding = %d, want 200", code)
	}
	if b.Name != DefaultBrandName {
		t.Fatalf("default brand name = %q, want %q", b.Name, DefaultBrandName)
	}
	if b.Name != "freerouter" {
		t.Fatalf("the generic default must be %q, got %q", "freerouter", b.Name)
	}
	if b.LogoURL != "" || b.Accent != "" || b.SupportURL != "" || b.DocsURL != "" {
		t.Fatalf("default branding must carry no logo/accent/links, got %+v", b)
	}
}

// TestBranding_ConfiguredValues: with core.Config.Branding populated, the route returns those
// exact operator-supplied display values — the SPA skins the product from config, no fork.
func TestBranding_ConfiguredValues(t *testing.T) {
	want := Branding{
		Name:       "Acme Inference",
		LogoURL:    "https://cdn.example.com/logo.svg",
		Accent:     "#ff5722",
		SupportURL: "https://support.example.com",
		DocsURL:    "https://docs.example.com",
	}
	h := NewHandler(Config{Branding: want})

	code, got := getBranding(t, h)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/branding = %d, want 200", code)
	}
	if got != want {
		t.Fatalf("configured branding round-trip = %+v, want %+v", got, want)
	}
}

// TestBranding_PublicUnauthenticated: the route carries no auth — it serves the same default
// with no Authorization header on the bare handler (public display metadata, like /health).
func TestBranding_PublicUnauthenticated(t *testing.T) {
	h := NewHandler(Config{})
	code, b := getBranding(t, h)
	if code != http.StatusOK {
		t.Fatalf("unauthenticated GET /api/v1/branding = %d, want 200 (public)", code)
	}
	if b.Name != "freerouter" {
		t.Fatalf("public default brand name = %q, want freerouter", b.Name)
	}
}
