package gateway_test

// branding_test.go proves the config-driven branding surface end-to-end (freerouter-ad9):
// FREEROUTER_BRAND_* env → LoadConfigFrom → Config.Branding, and a REAL gateway.Build serves
// GET /api/v1/branding as the generic default when unset and the configured values when set.
// Branding is public display metadata — the route is unauthenticated and touches no meter.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/gateway"
)

// TestConfig_BrandingFromEnv exercises the env→Config.Branding mapping at the LoadConfigFrom
// layer (no gateway boot needed): unset → the zero value (served as the generic default),
// set → the operator-supplied values.
func TestConfig_BrandingFromEnv(t *testing.T) {
	load := func(env map[string]string) (gateway.Config, error) {
		return gateway.LoadConfigFrom(func(k string) string { return env[k] })
	}

	// Unset → zero-value Branding (the core fills the generic default at serve time).
	cfg, err := load(nil)
	if err != nil {
		t.Fatalf("LoadConfigFrom(unset): %v", err)
	}
	if (cfg.Branding != core.Branding{}) {
		t.Fatalf("unset branding must be the zero value, got %+v", cfg.Branding)
	}

	// Set → every FREEROUTER_BRAND_* env lands on the corresponding field.
	cfg, err = load(map[string]string{
		gateway.EnvBrandName:       "Acme Inference",
		gateway.EnvBrandLogoURL:    "https://cdn.example.com/logo.svg",
		gateway.EnvBrandAccent:     "#ff5722",
		gateway.EnvBrandSupportURL: "https://support.example.com",
		gateway.EnvBrandDocsURL:    "https://docs.example.com",
	})
	if err != nil {
		t.Fatalf("LoadConfigFrom(branding set): %v", err)
	}
	want := core.Branding{
		Name:       "Acme Inference",
		LogoURL:    "https://cdn.example.com/logo.svg",
		Accent:     "#ff5722",
		SupportURL: "https://support.example.com",
		DocsURL:    "https://docs.example.com",
	}
	if cfg.Branding != want {
		t.Fatalf("branding from env = %+v, want %+v", cfg.Branding, want)
	}
}

// TestGateway_BrandingRoute_DefaultVsConfigured proves the route end-to-end on the REAL
// gateway.Build wiring: an unconfigured gateway serves the generic default, a branded one
// serves the configured values — both loaded through the exact env→LoadConfigFrom→Build path.
func TestGateway_BrandingRoute_DefaultVsConfigured(t *testing.T) {
	boot := func(t *testing.T, env map[string]string) *httptest.Server {
		t.Helper()
		env[gateway.EnvDSN] = filepath.Join(t.TempDir(), "meter.db")
		cfg, err := gateway.LoadConfigFrom(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("LoadConfigFrom: %v", err)
		}
		gw, err := gateway.Build(context.Background(), cfg)
		if err != nil {
			t.Fatalf("gateway.Build: %v", err)
		}
		srv := httptest.NewServer(gw.Handler)
		t.Cleanup(func() { srv.Close(); gw.Close() })
		return srv
	}

	getBranding := func(t *testing.T, srv *httptest.Server) core.Branding {
		t.Helper()
		// Unauthenticated — no Authorization header (public display metadata).
		resp, err := srv.Client().Get(srv.URL + "/api/v1/branding")
		if err != nil {
			t.Fatalf("GET /api/v1/branding: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/v1/branding = %d, want 200", resp.StatusCode)
		}
		var b core.Branding
		if err := json.NewDecoder(resp.Body).Decode(&b); err != nil {
			t.Fatalf("decode branding: %v", err)
		}
		return b
	}

	// Default: no brand env → generic "freerouter", no logo/accent/links.
	def := getBranding(t, boot(t, map[string]string{}))
	if def.Name != "freerouter" {
		t.Fatalf("default brand name = %q, want freerouter", def.Name)
	}
	if def.LogoURL != "" || def.Accent != "" {
		t.Fatalf("default branding must carry no logo/accent, got %+v", def)
	}

	// Configured: brand env → the operator values are served verbatim.
	got := getBranding(t, boot(t, map[string]string{
		gateway.EnvBrandName:   "Acme Inference",
		gateway.EnvBrandAccent: "#ff5722",
	}))
	if got.Name != "Acme Inference" || got.Accent != "#ff5722" {
		t.Fatalf("configured branding = %+v, want name=Acme Inference accent=#ff5722", got)
	}
}
