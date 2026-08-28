package main

// payment.go extends the browser-e2e harness with the REAL payment front doors
// (payment-payout §1/§2, freerouter-f0e): the consumer "Buy credits" checkout→webhook→credit
// loop and the provider "Withdraw earnings" payout. Nothing at the money seams is mocked
// beyond the two Polar CLIENTS the design isolates:
//
//   - The Polar hosted-checkout CLIENT is faked (e2eCheckoutClient) — instead of calling
//     Polar it returns a URL to the harness's OWN mock hosted-checkout page. The checkout
//     ENDPOINT (core.handleCheckout), the webhook RECEIVER (core.handleWebhook, real HMAC
//     verify via a real polar.Verifier behind the neutral pay.WebhookVerifier seam), and the
//     CreditWallet seam are all REAL. The
//     mock "pay" page signs a genuine order.created webhook (server-side, exactly as Polar
//     would) and posts it to the real receiver, so the loop is exercised end to end.
//   - The Polar payout CLIENT is the in-repo polar.FakePayoutClient. The payout ENDPOINT
//     (RequireProvider-gated), the crash-safe pay.Orchestrator, and the Disburse ledger leg
//     are all REAL — only the external transfer is faked, exactly as the design reserves.
//
// This mirrors gateway.go's Build wiring (cfg.Checkout / cfg.PayoutClient injection
// seams) additively, so the other e2e specs are unaffected.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/pay"
	"github.com/3dl-dev/freerouter/internal/pay/polar"
	"github.com/3dl-dev/freerouter/internal/provision"
)

// e2ePolarSecretRaw is the known webhook signing secret the harness uses for BOTH the real
// core Verifier and the mock "pay" endpoint that signs order.created webhooks. The browser
// never sees it — the harness signs server-side, exactly as real Polar would. (32 bytes.)
var e2ePolarSecretRaw = []byte("e2e-polar-webhook-secret-01234567")

// e2ePolarSecretB64 is the base64 form the polar.Verifier behind core.Config.Verifier is built from.
func e2ePolarSecretB64() string { return base64.StdEncoding.EncodeToString(e2ePolarSecretRaw) }

// checkoutSuccessURL is the app path Polar redirects the buyer back to after payment. The
// ?checkout=return marker lands the SPA in the "payment processing…" balance poll on load.
const checkoutSuccessURL = "/?checkout=return"

// creditPackCents maps the credit-pack product id the web app buys to a cents amount. The
// single pack the "Buy credits" button purchases is credits_5 = $5.00.
var creditPackCents = map[string]int64{
	"credits_5":  500,
	"credits_10": 1000,
}

// e2eCheckoutClient is the harness's fake pay.Checkout. Instead of calling Polar it
// returns a same-origin URL to the harness's OWN mock hosted-checkout page, carrying the
// stamped billing terminus, the pack amount (cents), and the success_url. The core checkout
// handler still resolves + stamps the caller's billing terminus; this only stands in for the
// external "open a hosted checkout" call.
type e2eCheckoutClient struct{}

// CreateCheckout returns the mock hosted-checkout page URL for the stamped account + pack.
func (c *e2eCheckoutClient) CreateCheckout(_ context.Context, p pay.CheckoutParams) (string, error) {
	cents := int64(500)
	if v, ok := creditPackCents[p.PriceRef]; ok {
		cents = v
	}
	q := url.Values{}
	q.Set("acct", p.Metadata["account_id"])
	q.Set("cents", strconv.FormatInt(cents, 10))
	q.Set("return", p.SuccessURL)
	return "/e2e/polar/checkout?" + q.Encode(), nil
}

var _ pay.Checkout = (*e2eCheckoutClient)(nil)

// e2eCheckoutPage renders the MOCK Polar hosted-checkout page the browser is redirected to.
// It shows the amount and a "Pay" action that hits the pay endpoint (which credits the wallet
// via a real signed webhook) and returns to the app's success_url.
func e2eCheckoutPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	acct := q.Get("acct")
	centsStr := q.Get("cents")
	ret := q.Get("return")
	cents, _ := strconv.ParseInt(centsStr, 10, 64)

	pay := url.Values{}
	pay.Set("acct", acct)
	pay.Set("cents", centsStr)
	pay.Set("return", ret)
	payURL := "/e2e/polar/pay?" + pay.Encode()

	html := `<!doctype html><html><head><meta charset="utf-8"><title>Polar Checkout (mock)</title></head><body>` +
		`<h1>Polar Checkout</h1>` +
		`<p data-testid="mock-checkout-account">account ` + htmlEscape(acct) + `</p>` +
		fmt.Sprintf(`<p data-testid="mock-checkout-amount">Pay $%d.%02d</p>`, cents/100, cents%100) +
		`<a id="mock-pay" data-testid="mock-pay" href="` + htmlEscape(payURL) + `">Pay now</a>` +
		`</body></html>`
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(html))
}

// e2ePayHandler simulates the buyer completing payment on Polar: it signs a genuine
// order.created webhook (server-side, with the same secret the real Verifier holds) and posts
// it IN-PROCESS to the real webhook receiver on the root handler, then redirects to the app's
// success_url. This exercises the REAL HMAC verify + CreditWallet seam — only the checkout
// client and this hosted-page stand-in are fakes. root is a pointer so it can reference the
// mux assembled after this handler is built.
func e2ePayHandler(root *http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		acct := q.Get("acct")
		cents, _ := strconv.ParseInt(q.Get("cents"), 10, 64)
		ret := q.Get("return")
		if ret == "" {
			ret = checkoutSuccessURL
		}

		body := []byte(fmt.Sprintf(`{"type":"order.created","data":{"amount":%d,"metadata":{"account_id":%q}}}`, cents, acct))
		id := "wh-e2e-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		mac := hmac.New(sha256.New, e2ePolarSecretRaw)
		mac.Write([]byte(id + "." + ts + "." + string(body)))

		req := httptest.NewRequest(http.MethodPost, "/api/v1/credits/webhook/polar", bytes.NewReader(body))
		req.Header.Set("webhook-id", id)
		req.Header.Set("webhook-timestamp", ts)
		req.Header.Set("webhook-signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
		req.Header.Set("Content-Type", "application/json")

		rec := httptest.NewRecorder()
		(*root).ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			http.Error(w, "mock webhook credit failed: status "+strconv.Itoa(rec.Code), http.StatusBadGateway)
			return
		}
		http.Redirect(w, r, ret, http.StatusFound)
	}
}

// htmlEscape is a tiny escaper for the two attribute/text values the mock page interpolates
// (an account id and a same-origin URL) — enough to keep the fixture page well-formed.
func htmlEscape(s string) string {
	repl := map[rune]string{'&': "&amp;", '<': "&lt;", '>': "&gt;", '"': "&quot;", '\'': "&#39;"}
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if e, ok := repl[r]; ok {
			out = append(out, []rune(e)...)
		} else {
			out = append(out, r)
		}
	}
	return string(out)
}

// ─── Provider payout (money-OUT) harness wiring (payment-payout §2, outcome 12) ──────

// payoutProviderKey is the well-formed freerouter Bearer minted onto a PROVIDER-flagged tenant
// seeded with an accrued earning balance, so the withdraw-earnings spec signs in and pays out.
const payoutProviderKey = "fr-sk-33333333333333333333333333333333"

// payoutProviderAccountID is that provider's metering-library account — provider-namespaced (so
// RequireProvider admits it) and its OWN billing terminus (so its accrued balance and payout
// never perturb the op-root wallet the other specs assert against).
var payoutProviderAccountID = provision.ProviderAccountPrefix + "-payout-e2e"

// payoutAccruedMicro is the provider's pre-seeded accrued earnings ($3.00) — the sub-wallet
// balance IS the accrual (payment-payout "What exists today"). The withdraw pays out the full amount.
const payoutAccruedMicro = 3_000_000

// payoutDestination is the provider's external Polar connected-account id, pre-set in the
// destination store (the real OAuth connect flow is operator-reserved go-live).
const payoutDestination = "acct_polar_connected_e2e"

// payout503ProviderKey / payout503ProviderAccountID are a SECOND provider used only by the
// 503-path spec. The happy-path withdraw drains payoutProviderAccountID to zero, which would
// disable the withdraw button; a distinct always-funded provider keeps the two sub-tests
// order-independent within a run. Its payout endpoint is intercepted client-side, so it is
// never actually drained.
const payout503ProviderKey = "fr-sk-44444444444444444444444444444444"

var payout503ProviderAccountID = provision.ProviderAccountPrefix + "-payout503-e2e"

// seedPayoutProvider provisions the provider-flagged tenants the withdraw-earnings spec signs
// in as — each its OWN billing terminus pre-credited with accrued earnings, holding a fixed
// key. Two are seeded: the primary (drained by the happy-path withdraw) and a second reserved
// for the 503-path spec (kept funded so its withdraw button stays enabled).
func seedPayoutProvider(ctx context.Context, d *metering.Runtime) error {
	for _, p := range []struct {
		account string
		key     string
	}{
		{payoutProviderAccountID, payoutProviderKey},
		{payout503ProviderAccountID, payout503ProviderKey},
	} {
		if err := d.SeedBillingRoot(ctx, p.account, "sandbox", 0, payoutAccruedMicro); err != nil {
			return fmt.Errorf("seed payout provider tenant %q: %w", p.account, err)
		}
		if err := d.MintKey(ctx, p.key, p.account, "op-root", metering.RoleTenant, 0, 0); err != nil {
			return fmt.Errorf("mint payout provider key %q: %w", p.account, err)
		}
	}
	return nil
}

// newPayoutOrchestrator builds the REAL payout orchestrator over the linked meter + the SAME
// provisioner (its Disburse/CreditWallet ledger legs), with the in-repo FakePayoutClient
// standing in for the external transfer and a destination store pre-set for the seeded
// providers. This is the exact wiring gateway.go's Build does when cfg.PayoutClient is injected.
func newPayoutOrchestrator(d *metering.Runtime, prov *provision.DevProvisioner) *pay.Orchestrator {
	dests := pay.NewMemoryDestinationStore()
	_ = dests.SetDestination(context.Background(), payoutProviderAccountID, payoutDestination)
	_ = dests.SetDestination(context.Background(), payout503ProviderAccountID, payoutDestination)
	return pay.NewOrchestrator(prov, d.Meter, polar.NewFakePayoutClient(), dests)
}
