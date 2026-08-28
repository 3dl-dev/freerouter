package gateway_test

// GROUND SOURCE (real Build, real DB, real HTTP): proves the payment-IN routes wire from
// config through gateway.Build (the exact path cmd/freerouter runs) and drives the loop:
//
//	signup → checkout (stamps the tenant's billing terminus) → order.created webhook
//	  (unauthenticated, HMAC-verified) → wallet credited → replay is a no-op.
//
// A second gateway with NO Polar config proves degrade-clean: the webhook route is absent
// (404) and checkout returns a clean 503 — the rest of the gateway boots unaffected.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/gateway"
	"github.com/3dl-dev/freerouter/internal/pay"
)

// recordingCheckout is the injected fake pay.Checkout — it records the stamped metadata so
// the test can assert the caller's billing terminus rode onto the checkout.
type recordingCheckout struct {
	url      string
	lastMeta map[string]string
}

func (r *recordingCheckout) CreateCheckout(_ context.Context, p pay.CheckoutParams) (string, error) {
	r.lastMeta = p.Metadata
	return r.url, nil
}

var gwWebhookSecretRaw = []byte("gateway-webhook-secret-0123456789")

func gwWebhookSecretB64() string { return base64.StdEncoding.EncodeToString(gwWebhookSecretRaw) }

func signGwWebhook(id string, ts time.Time, body []byte) http.Header {
	tsStr := strconv.FormatInt(ts.Unix(), 10)
	mac := hmac.New(sha256.New, gwWebhookSecretRaw)
	mac.Write([]byte(id + "." + tsStr + "." + string(body)))
	h := http.Header{}
	h.Set("webhook-id", id)
	h.Set("webhook-timestamp", tsStr)
	h.Set("webhook-signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	h.Set("Content-Type", "application/json")
	return h
}

func TestGateway_PaymentIn_CheckoutWebhookCreditLoop(t *testing.T) {
	rc := &recordingCheckout{url: "https://checkout.polar.sh/session-1"}
	dsn := filepath.Join(t.TempDir(), "meter.db")
	gw, err := gateway.Build(context.Background(), gateway.Config{
		Backend:              "sqlite",
		DSN:                  dsn,
		ListenAddr:           ":0",
		PaymentWebhookSecret: gwWebhookSecretB64(),
		Checkout:             rc,
		CheckoutSuccessURL:   "https://app/welcome",
	})
	if err != nil {
		t.Fatalf("gateway.Build: %v", err)
	}
	defer gw.Close()

	srv := httptest.NewServer(gw.Handler)
	defer srv.Close()
	client := srv.Client()

	// (1) Signup — the minted tenant is its own billing terminus (SeedBillingRoot).
	var signup core.SignupResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/signup", "",
		core.SignupRequest{DisplayName: "Payer Co"}, http.StatusCreated, &signup)
	bearer := signup.Data.APIKey
	account := signup.Data.AccountID
	if bearer == "" || account == "" {
		t.Fatalf("signup returned empty key/account: %+v", signup.Data)
	}

	// (2) Open a checkout — the caller's billing terminus is stamped as metadata.account_id.
	var checkout core.CheckoutResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/credits/checkout", bearer,
		core.CheckoutRequest{ProductID: "prod_credits"}, http.StatusOK, &checkout)
	if checkout.CheckoutURL != rc.url {
		t.Fatalf("checkout_url = %q, want %q", checkout.CheckoutURL, rc.url)
	}
	if rc.lastMeta["account_id"] != account {
		t.Fatalf("stamped account_id = %q, want the tenant's terminus %q", rc.lastMeta["account_id"], account)
	}

	// (3) The order.created webhook (unauthenticated, HMAC-verified) credits that terminus.
	// 250 cents × 10_000 = 2_500_000 µUSD ($2.50).
	body := []byte(`{"type":"order.created","data":{"amount":250,"metadata":{"account_id":"` + account + `"}}}`)
	hdr := signGwWebhook("wh_gw_1", time.Now(), body)
	if code := postGwWebhook(t, client, srv.URL, hdr, body); code != http.StatusOK {
		t.Fatalf("webhook delivery status = %d, want 200", code)
	}

	// (4) The wallet reads the credit back through the seam over the durable store.
	var credits core.CreditsResponse
	doJSON(t, client, http.MethodGet, srv.URL+"/api/v1/credits", bearer, nil, http.StatusOK, &credits)
	if credits.Data.BalanceMicro != 2_500_000 {
		t.Fatalf("balance after webhook = %d µUSD, want 2_500_000", credits.Data.BalanceMicro)
	}

	// (5) A Polar REDELIVERY is a safe no-op: same reference, credited exactly once.
	if code := postGwWebhook(t, client, srv.URL, hdr, body); code != http.StatusOK {
		t.Fatalf("webhook replay status = %d, want 200", code)
	}
	doJSON(t, client, http.MethodGet, srv.URL+"/api/v1/credits", bearer, nil, http.StatusOK, &credits)
	if credits.Data.BalanceMicro != 2_500_000 {
		t.Fatalf("balance after replay = %d µUSD, want 2_500_000 (no double-credit)", credits.Data.BalanceMicro)
	}
}

func TestGateway_PaymentIn_DegradeCleanWhenUnset(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "meter.db")
	// No POLAR_WEBHOOK_SECRET, no POLAR_ACCESS_TOKEN, no injected checkout client.
	gw, err := gateway.Build(context.Background(), gateway.Config{Backend: "sqlite", DSN: dsn, ListenAddr: ":0"})
	if err != nil {
		t.Fatalf("gateway.Build: %v", err)
	}
	defer gw.Close()

	srv := httptest.NewServer(gw.Handler)
	defer srv.Close()
	client := srv.Client()

	var signup core.SignupResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/signup", "",
		core.SignupRequest{DisplayName: "NoPay Co"}, http.StatusCreated, &signup)
	bearer := signup.Data.APIKey

	// Checkout without a configured client → clean 503 (route present, degraded).
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/credits/checkout", bearer,
		core.CheckoutRequest{ProductID: "prod_credits"}, http.StatusServiceUnavailable, nil)

	// Webhook route absent without a verifier → 404.
	body := []byte(`{"type":"order.created"}`)
	if code := postGwWebhook(t, client, srv.URL, signGwWebhook("wh_x", time.Now(), body), body); code != http.StatusNotFound {
		t.Fatalf("webhook status = %d, want 404 (route absent without a secret)", code)
	}
}

func postGwWebhook(t *testing.T, client *http.Client, base string, hdr http.Header, body []byte) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/api/v1/credits/webhook/polar", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new webhook request: %v", err)
	}
	for k, vs := range hdr {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST webhook: %v", err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}
