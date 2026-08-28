package core_test

// Ground-source httptest coverage for the payment-IN HTTP layer (payment-payout §1):
//   - the UNAUTHENTICATED Polar webhook receiver credits the stamped account EXACTLY ONCE
//     (a signed order.created), a REPLAY is a 200 no-op (reference idempotency), a bad
//     signature is 400, and an oversized body is 413;
//   - the tenant-authenticated checkout opens a Polar session stamping metadata.account_id
//     with the caller's billing terminus; unauthenticated is 401; a missing checkout client
//     (no POLAR_ACCESS_TOKEN) is a clean 503.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/core"
	frmeter "github.com/3dl-dev/freerouter/internal/meter"
	"github.com/3dl-dev/freerouter/internal/pay"
	"github.com/3dl-dev/freerouter/internal/pay/polar"
	"github.com/3dl-dev/freerouter/internal/provision"
)

// devProvisioner builds the real dev provisioner over the linked meter (op-root parent),
// so checkout tests resolve a genuine billing terminus through the seam.
func devProvisioner(t *testing.T, d *metering.Runtime) frmeter.Provisioner {
	t.Helper()
	return provision.NewDev(d, d.Meter, provision.WithParentAccountID("op-root"))
}

// --- fakes -------------------------------------------------------------------

// fakeProvisioner records CreditWallet calls and models the seam's reference idempotency: a
// repeated non-empty reference is a no-op (credits exactly once), mirroring the linked ledger.
type fakeProvisioner struct {
	frmeter.Provisioner // embedded; only CreditWallet is exercised
	mu                  sync.Mutex
	credited            map[string]int64 // accountID -> running balance (µUSD)
	refs                map[string]bool  // applied idempotency references
	calls               []creditCall
}

type creditCall struct {
	Account   string
	Amount    int64
	Reference string
}

func newFakeProvisioner() *fakeProvisioner {
	return &fakeProvisioner{credited: map[string]int64{}, refs: map[string]bool{}}
}

func (f *fakeProvisioner) CreditWallet(_ context.Context, accountID string, amountMicro int64, reference string) (frmeter.Balance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, creditCall{accountID, amountMicro, reference})
	if reference != "" && f.refs[reference] {
		// Duplicate reference: atomic no-op, return current balance (redelivered webhook).
		return frmeter.Balance{BillingAccountID: accountID, BalanceMicro: f.credited[accountID]}, nil
	}
	if reference != "" {
		f.refs[reference] = true
	}
	f.credited[accountID] += amountMicro
	return frmeter.Balance{BillingAccountID: accountID, BalanceMicro: f.credited[accountID]}, nil
}

func (f *fakeProvisioner) balance(accountID string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.credited[accountID]
}

func (f *fakeProvisioner) creditCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// fakeCheckout records the last CheckoutParams and returns a canned URL.
type fakeCheckout struct {
	url    string
	params pay.CheckoutParams
}

func (f *fakeCheckout) CreateCheckout(_ context.Context, p pay.CheckoutParams) (string, error) {
	f.params = p
	return f.url, nil
}

// --- webhook signing helper --------------------------------------------------

var webhookSecretRaw = []byte("core-webhook-test-secret-abcdefgh")

func webhookSecretB64() string { return base64.StdEncoding.EncodeToString(webhookSecretRaw) }

func signWebhook(id string, ts time.Time, body []byte) http.Header {
	tsStr := strconv.FormatInt(ts.Unix(), 10)
	mac := hmac.New(sha256.New, webhookSecretRaw)
	mac.Write([]byte(id + "." + tsStr + "." + string(body)))
	h := http.Header{}
	h.Set("webhook-id", id)
	h.Set("webhook-timestamp", tsStr)
	h.Set("webhook-signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	h.Set("Content-Type", "application/json")
	return h
}

func postWebhook(t *testing.T, srv *httptest.Server, hdr http.Header, body []byte) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/api/v1/credits/webhook/polar", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for k, vs := range hdr {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("POST webhook: %v", err)
	}
	return resp
}

// --- webhook tests -----------------------------------------------------------

func webhookServer(t *testing.T, prov frmeter.Provisioner) *httptest.Server {
	t.Helper()
	d := bootMeter(t)
	v, err := polar.NewVerifier(webhookSecretB64())
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: d.Meter, Provisioner: prov, Verifier: v}))
	t.Cleanup(srv.Close)
	return srv
}

func TestPolarWebhookCreditsExactlyOnce(t *testing.T) {
	prov := newFakeProvisioner()
	srv := webhookServer(t, prov)

	body := []byte(`{"type":"order.created","data":{"amount":500,"metadata":{"account_id":"acct-42"}}}`)
	hdr := signWebhook("wh_once", time.Now(), body)

	// First delivery credits acct-42 by 500 cents × 10_000 = 5_000_000 µUSD.
	resp := postWebhook(t, srv, hdr, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first delivery status = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
	if got := prov.balance("acct-42"); got != 5_000_000 {
		t.Fatalf("balance after first delivery = %d, want 5_000_000", got)
	}

	// Replay of the SAME event: 200 and NO double-credit (reference idempotency).
	replay := postWebhook(t, srv, hdr, body)
	if replay.StatusCode != http.StatusOK {
		t.Fatalf("replay status = %d, want 200", replay.StatusCode)
	}
	replay.Body.Close()
	if got := prov.balance("acct-42"); got != 5_000_000 {
		t.Fatalf("balance after replay = %d, want 5_000_000 (no double-credit)", got)
	}
	// The seam saw two calls but applied one — proves once-only rides the reference.
	if prov.creditCount() != 2 {
		t.Fatalf("CreditWallet calls = %d, want 2 (both delivered; the seam dedups)", prov.creditCount())
	}
	if len(prov.calls) > 0 && prov.calls[0].Reference != "polar:wh_once:order.created" {
		t.Fatalf("reference = %q, want polar:wh_once:order.created", prov.calls[0].Reference)
	}
}

func TestPolarWebhookIgnoresCheckoutCreated(t *testing.T) {
	prov := newFakeProvisioner()
	srv := webhookServer(t, prov)

	body := []byte(`{"type":"checkout.created","data":{"amount":500,"metadata":{"account_id":"acct-42"}}}`)
	hdr := signWebhook("wh_intent", time.Now(), body)
	resp := postWebhook(t, srv, hdr, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("checkout.created status = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
	if got := prov.balance("acct-42"); got != 0 {
		t.Fatalf("balance = %d, want 0 (never credit before capture)", got)
	}
}

func TestPolarWebhookBadSignature(t *testing.T) {
	prov := newFakeProvisioner()
	srv := webhookServer(t, prov)

	body := []byte(`{"type":"order.created","data":{"amount":500,"metadata":{"account_id":"acct-42"}}}`)
	hdr := signWebhook("wh_bad", time.Now(), body)
	hdr.Set("webhook-signature", "v1,"+base64.StdEncoding.EncodeToString([]byte("nope")))

	resp := postWebhook(t, srv, hdr, body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad signature status = %d, want 400", resp.StatusCode)
	}
	resp.Body.Close()
	if got := prov.balance("acct-42"); got != 0 {
		t.Fatalf("balance = %d, want 0 (unverified body never credited)", got)
	}
}

func TestPolarWebhookOversizedBody(t *testing.T) {
	prov := newFakeProvisioner()
	srv := webhookServer(t, prov)

	// >1 MB body; rejected before verify/parse.
	big := []byte(`{"type":"order.created","data":{"metadata":{"pad":"` + strings.Repeat("x", (1<<20)+1024) + `"}}}`)
	hdr := signWebhook("wh_big", time.Now(), big)
	resp := postWebhook(t, srv, hdr, big)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestPolarWebhookRouteAbsentWithoutVerifier(t *testing.T) {
	prov := newFakeProvisioner()
	d := bootMeter(t)
	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: d.Meter, Provisioner: prov}))
	t.Cleanup(srv.Close)

	body := []byte(`{"type":"order.created"}`)
	resp := postWebhook(t, srv, signWebhook("wh_x", time.Now(), body), body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("webhook status = %d, want 404 (route absent without a verifier)", resp.StatusCode)
	}
}

// --- checkout tests ----------------------------------------------------------

func TestCheckoutStampsBillingTerminus(t *testing.T) {
	fc := &fakeCheckout{url: "https://checkout.polar.sh/session-1"}
	d := bootMeter(t)
	p := devProvisioner(t, d)
	srv := httptest.NewServer(core.NewHandler(core.Config{
		Meter:              d.Meter,
		Provisioner:        p,
		Checkout:           fc,
		CheckoutSuccessURL: "https://app/welcome",
	}))
	t.Cleanup(srv.Close)

	resp := postJSON(t, srv, "/api/v1/credits/checkout", validKey, core.CheckoutRequest{PriceRef: "prod_credits"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("checkout status = %d, want 200", resp.StatusCode)
	}
	var out core.CheckoutResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode checkout: %v", err)
	}
	resp.Body.Close()
	if out.CheckoutURL != fc.url {
		t.Fatalf("checkout_url = %q, want %q", out.CheckoutURL, fc.url)
	}
	// validKey resolves to dev-1, whose billing terminus is op-root — the stamped account.
	if fc.params.Metadata["account_id"] != "op-root" {
		t.Fatalf("stamped account_id = %q, want op-root (the caller's billing terminus)", fc.params.Metadata["account_id"])
	}
	if fc.params.PriceRef != "prod_credits" {
		t.Fatalf("price_ref = %q, want prod_credits", fc.params.PriceRef)
	}
	if fc.params.SuccessURL != "https://app/welcome" {
		t.Fatalf("success_url = %q, want the configured URL", fc.params.SuccessURL)
	}
}

func TestCheckoutUnauthenticated(t *testing.T) {
	fc := &fakeCheckout{url: "https://checkout.polar.sh/session-1"}
	d := bootMeter(t)
	p := devProvisioner(t, d)
	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: d.Meter, Provisioner: p, Checkout: fc}))
	t.Cleanup(srv.Close)

	resp := postJSON(t, srv, "/api/v1/credits/checkout", "", core.CheckoutRequest{PriceRef: "prod_credits"})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated checkout status = %d, want 401", resp.StatusCode)
	}
}

func TestCheckoutMissingClientReturns503(t *testing.T) {
	d := bootMeter(t)
	p := devProvisioner(t, d)
	// No Checkout client configured (POLAR_ACCESS_TOKEN unset) — clean 503.
	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: d.Meter, Provisioner: p}))
	t.Cleanup(srv.Close)

	resp := postJSON(t, srv, "/api/v1/credits/checkout", validKey, core.CheckoutRequest{PriceRef: "prod_credits"})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("checkout without client status = %d, want 503", resp.StatusCode)
	}
}

func TestCheckoutRequiresProductID(t *testing.T) {
	fc := &fakeCheckout{url: "https://checkout.polar.sh/session-1"}
	d := bootMeter(t)
	p := devProvisioner(t, d)
	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: d.Meter, Provisioner: p, Checkout: fc}))
	t.Cleanup(srv.Close)

	resp := postJSON(t, srv, "/api/v1/credits/checkout", validKey, core.CheckoutRequest{})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("checkout without product_id status = %d, want 400", resp.StatusCode)
	}
}
