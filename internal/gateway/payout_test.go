package gateway_test

// GROUND SOURCE (real gateway.Build over durable SQLite, real HTTP): the payout config
// DEGRADE + WIRE behavior (freerouter-4ba). POLAR_ACCESS_TOKEN unset → POST /api/v1/payouts
// serves a clean 503 for a provider (real payout is operator-reserved go-live) while the rest
// of the gateway boots normally. An injected payout client (the test fake) wires the
// orchestrator, so the same route degrades PAST 503 to a 400 (no payout destination
// configured — the reserved connect flow), proving the orchestrator is live.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/gateway"
	"github.com/3dl-dev/freerouter/internal/pay/polar"
)

func buildPayoutGateway(t *testing.T, cfg gateway.Config) *httptest.Server {
	t.Helper()
	cfg.Backend = metering.BackendSQLite
	cfg.DSN = filepath.Join(t.TempDir(), "meter.db")
	g, err := gateway.Build(context.Background(), cfg)
	if err != nil {
		t.Fatalf("build gateway: %v", err)
	}
	t.Cleanup(func() { _ = g.Close() })
	srv := httptest.NewServer(g.Handler)
	t.Cleanup(srv.Close)
	return srv
}

// providerBearer self-registers a provider through the built gateway and returns its key.
func providerBearer(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	body, _ := json.Marshal(core.SignupRequest{DisplayName: "acme"})
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/api/v1/providers/signup", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("provider signup: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("provider signup status = %d, want 201", resp.StatusCode)
	}
	var out core.SignupResponse
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out.Data.APIKey == "" {
		t.Fatal("provider signup returned empty key")
	}
	return out.Data.APIKey
}

func postPayout(t *testing.T, srv *httptest.Server, bearer string) *http.Response {
	t.Helper()
	body, _ := json.Marshal(core.PayoutRequest{AmountUSD: 1})
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/api/v1/payouts", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("post payout: %v", err)
	}
	return resp
}

// TestGateway_PayoutUnconfigured_503 — no Polar token, no injected client → 503 for a provider.
func TestGateway_PayoutUnconfigured_503(t *testing.T) {
	srv := buildPayoutGateway(t, gateway.Config{}) // no PolarAccessToken, no PayoutClient
	key := providerBearer(t, srv)

	resp := postPayout(t, srv, key)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("payout status with no config = %d, want 503", resp.StatusCode)
	}

	// The rest of the gateway is unaffected — health still serves.
	h, err := srv.Client().Get(srv.URL + "/health")
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	h.Body.Close()
	if h.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d, want 200 (payout degrade must not affect boot)", h.StatusCode)
	}
}

// TestGateway_PayoutWired_PastDegrade — an injected fake payout client wires the orchestrator,
// so the route degrades PAST 503: a provider with no destination set gets 400, proving the
// orchestrator (not the 503 stub) handled the request.
func TestGateway_PayoutWired_PastDegrade(t *testing.T) {
	srv := buildPayoutGateway(t, gateway.Config{PayoutClient: polar.NewFakePayoutClient()})
	key := providerBearer(t, srv)

	resp := postPayout(t, srv, key)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("wired payout (no destination) status = %d, want 400 (orchestrator live, not 503)", resp.StatusCode)
	}
}

// TestLoadConfig_PaymentEnv — the loader reads the NEUTRAL PAYMENT_* env vars, accepts the
// POLAR_* names as back-compat aliases, and leaves everything empty (degrade → 503) when unset.
func TestLoadConfig_PaymentEnv(t *testing.T) {
	t.Run("neutral names", func(t *testing.T) {
		env := map[string]string{
			"PAYMENT_PROCESSOR":      "polar",
			"PAYMENT_ACCESS_TOKEN":   "tok_abc",
			"PAYMENT_API_BASE":       "https://sandbox.polar.sh",
			"PAYMENT_WEBHOOK_SECRET": "c2VjcmV0",
		}
		cfg, err := gateway.LoadConfigFrom(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		if cfg.PaymentProcessor != "polar" {
			t.Fatalf("PaymentProcessor = %q, want polar", cfg.PaymentProcessor)
		}
		if cfg.PaymentAccessToken != "tok_abc" {
			t.Fatalf("PaymentAccessToken = %q, want tok_abc", cfg.PaymentAccessToken)
		}
		if cfg.PaymentAPIBase != "https://sandbox.polar.sh" {
			t.Fatalf("PaymentAPIBase = %q, want the sandbox base", cfg.PaymentAPIBase)
		}
		if cfg.PaymentWebhookSecret != "c2VjcmV0" {
			t.Fatalf("PaymentWebhookSecret = %q, want the neutral secret", cfg.PaymentWebhookSecret)
		}
	})
	t.Run("polar aliases (back-compat)", func(t *testing.T) {
		env := map[string]string{
			"POLAR_ACCESS_TOKEN":   "polar_tok_abc",
			"POLAR_API_BASE":       "https://sandbox.polar.sh",
			"POLAR_WEBHOOK_SECRET": "cG9sYXI=",
		}
		cfg, err := gateway.LoadConfigFrom(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		if cfg.PaymentAccessToken != "polar_tok_abc" {
			t.Fatalf("alias PaymentAccessToken = %q, want polar_tok_abc", cfg.PaymentAccessToken)
		}
		if cfg.PaymentAPIBase != "https://sandbox.polar.sh" {
			t.Fatalf("alias PaymentAPIBase = %q, want the sandbox base", cfg.PaymentAPIBase)
		}
		if cfg.PaymentWebhookSecret != "cG9sYXI=" {
			t.Fatalf("alias PaymentWebhookSecret = %q, want the polar-aliased secret", cfg.PaymentWebhookSecret)
		}
	})
	t.Run("neutral wins over alias", func(t *testing.T) {
		env := map[string]string{"PAYMENT_ACCESS_TOKEN": "neutral_tok", "POLAR_ACCESS_TOKEN": "polar_tok"}
		cfg, err := gateway.LoadConfigFrom(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		if cfg.PaymentAccessToken != "neutral_tok" {
			t.Fatalf("PaymentAccessToken = %q, want neutral_tok (neutral name wins over alias)", cfg.PaymentAccessToken)
		}
	})
	t.Run("unset degrades clean", func(t *testing.T) {
		cfg, err := gateway.LoadConfigFrom(func(string) string { return "" })
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		if cfg.PaymentAccessToken != "" || cfg.PaymentAPIBase != "" || cfg.PaymentWebhookSecret != "" || cfg.PaymentProcessor != "" {
			t.Fatalf("unset payment config not empty: token=%q base=%q secret=%q proc=%q",
				cfg.PaymentAccessToken, cfg.PaymentAPIBase, cfg.PaymentWebhookSecret, cfg.PaymentProcessor)
		}
	})
}
