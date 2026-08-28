package gateway_test

// profile_test.go proves the DEPLOYMENT PROFILE preset (freerouter-a28): FREEROUTER_PROFILE
// seeds a bundle of coherence defaults (today: signup open/closed), an explicit individual env
// var always overrides the profile default (precedence), an unknown profile is a clean boot
// error, and — end-to-end over a real gateway.Build — a CLOSED/personal gateway does not expose
// the self-serve signup route while an OPEN/operated one does. Nothing here touches payment env.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/internal/gateway"
)

// TestConfig_ProfileDefaultsAndSignupPrecedence exercises the four precedence cases plus the
// unknown-profile boot error, all at the LoadConfigFrom layer (no gateway boot needed).
func TestConfig_ProfileDefaultsAndSignupPrecedence(t *testing.T) {
	load := func(env map[string]string) (gateway.Config, error) {
		return gateway.LoadConfigFrom(func(k string) string { return env[k] })
	}

	// (1) Unset profile → personal-gateway default: signup CLOSED. This is the zero-config
	// default cmd/freerouter boots into.
	cfg, err := load(nil)
	if err != nil {
		t.Fatalf("LoadConfigFrom(unset): %v", err)
	}
	if cfg.Profile != gateway.ProfilePersonalGateway {
		t.Fatalf("unset profile = %q, want %q", cfg.Profile, gateway.ProfilePersonalGateway)
	}
	if !cfg.SignupClosed {
		t.Fatal("personal-gateway (default) must default signup CLOSED")
	}

	// (2) operated-marketplace → signup OPEN.
	cfg, err = load(map[string]string{gateway.EnvProfile: gateway.ProfileOperatedMarketplace})
	if err != nil {
		t.Fatalf("LoadConfigFrom(operated): %v", err)
	}
	if cfg.SignupClosed {
		t.Fatal("operated-marketplace must default signup OPEN")
	}

	// (2b) reseller-root is a SYNONYM of operated-marketplace — identical signup default.
	cfg, err = load(map[string]string{gateway.EnvProfile: gateway.ProfileResellerRoot})
	if err != nil {
		t.Fatalf("LoadConfigFrom(reseller): %v", err)
	}
	if cfg.SignupClosed {
		t.Fatal("reseller-root (synonym of operated) must default signup OPEN")
	}

	// (3) PRECEDENCE — explicit FREEROUTER_SIGNUP=open OVERRIDES the personal-gateway closed default.
	cfg, err = load(map[string]string{
		gateway.EnvProfile: gateway.ProfilePersonalGateway,
		gateway.EnvSignup:  "open",
	})
	if err != nil {
		t.Fatalf("LoadConfigFrom(personal+signup=open): %v", err)
	}
	if cfg.SignupClosed {
		t.Fatal("explicit FREEROUTER_SIGNUP=open must override the personal-gateway closed default")
	}

	// (3b) PRECEDENCE — explicit FREEROUTER_SIGNUP=closed OVERRIDES the operated open default.
	cfg, err = load(map[string]string{
		gateway.EnvProfile: gateway.ProfileOperatedMarketplace,
		gateway.EnvSignup:  "closed",
	})
	if err != nil {
		t.Fatalf("LoadConfigFrom(operated+signup=closed): %v", err)
	}
	if !cfg.SignupClosed {
		t.Fatal("explicit FREEROUTER_SIGNUP=closed must override the operated open default")
	}

	// (3c) PRECEDENCE — an explicit FREEROUTER_METER_BACKEND wins over the profile (the profile
	// never clobbers an explicitly-set individual knob).
	cfg, err = load(map[string]string{
		gateway.EnvProfile: gateway.ProfileOperatedMarketplace,
		gateway.EnvBackend: "tablestorage",
		gateway.EnvDSN:     "conn",
	})
	if err != nil {
		t.Fatalf("LoadConfigFrom(operated+backend): %v", err)
	}
	if string(cfg.Backend) != "tablestorage" {
		t.Fatalf("explicit backend = %q, want tablestorage (profile must not clobber it)", cfg.Backend)
	}

	// (4) Unknown profile → clean boot error, not a silent default.
	if _, err := load(map[string]string{gateway.EnvProfile: "bogus"}); err == nil {
		t.Fatal("unknown FREEROUTER_PROFILE must be a clean boot error")
	} else if !strings.Contains(err.Error(), "FREEROUTER_PROFILE") {
		t.Fatalf("unknown-profile error should name the env var, got: %v", err)
	}
}

// TestGateway_SignupGating_ClosedVsOpen proves the gate end-to-end on the REAL gateway.Build
// wiring: a CLOSED (personal) gateway does not self-serve signup (route absent → 404) yet stays
// otherwise live (health 200), while an OPEN (operated) gateway serves signup (201). The config
// is loaded through LoadConfigFrom so the exact env→profile→Build path is exercised.
func TestGateway_SignupGating_ClosedVsOpen(t *testing.T) {
	boot := func(t *testing.T, env map[string]string) *httptest.Server {
		t.Helper()
		env[gateway.EnvDSN] = filepath.Join(t.TempDir(), "meter.db") // durable SQLite per case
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

	post := func(t *testing.T, srv *httptest.Server, path string) int {
		t.Helper()
		resp, err := srv.Client().Post(srv.URL+path, "application/json", strings.NewReader(`{"display_name":"x"}`))
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	// CLOSED (default personal-gateway): self-serve signup routes are absent (404); the gateway
	// is still live (health 200).
	closed := boot(t, map[string]string{}) // no profile → personal-gateway → signup closed
	if got := post(t, closed, "/api/v1/signup"); got != http.StatusNotFound {
		t.Fatalf("closed gateway POST /api/v1/signup = %d, want 404 (route absent)", got)
	}
	if got := post(t, closed, "/api/v1/providers/signup"); got != http.StatusNotFound {
		t.Fatalf("closed gateway POST /api/v1/providers/signup = %d, want 404 (route absent)", got)
	}
	if resp, err := closed.Client().Get(closed.URL + "/healthz"); err != nil {
		t.Fatalf("healthz: %v", err)
	} else {
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("closed gateway is not otherwise live: /healthz = %d, want 200", resp.StatusCode)
		}
	}

	// OPEN (operated-marketplace): self-serve signup is mounted and mints a tenant (201).
	open := boot(t, map[string]string{gateway.EnvProfile: gateway.ProfileOperatedMarketplace})
	if got := post(t, open, "/api/v1/signup"); got != http.StatusCreated {
		t.Fatalf("open gateway POST /api/v1/signup = %d, want 201", got)
	}

	// PRECEDENCE end-to-end: a personal (closed-by-default) gateway with FREEROUTER_SIGNUP=open
	// serves signup — the individual knob overrides the profile at the live boot.
	override := boot(t, map[string]string{gateway.EnvSignup: "open"})
	if got := post(t, override, "/api/v1/signup"); got != http.StatusCreated {
		t.Fatalf("personal+FREEROUTER_SIGNUP=open POST /api/v1/signup = %d, want 201 (override)", got)
	}
}
