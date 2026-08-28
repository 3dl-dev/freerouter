package core

// payment.go is freerouter's REAL payment-IN HTTP layer (wallet top-up): the two endpoints that
// turn a hosted checkout into a credited sub-wallet. Both hold PROCESSOR-NEUTRAL seams (pay.Checkout
// / pay.WebhookVerifier) — Polar is one impl; a self-hoster can substitute their own.
//
//   - POST /api/v1/credits/checkout — TENANT-AUTHENTICATED. Resolves the caller's billing
//     terminus (Meter.Balance) and opens a hosted checkout stamping
//     metadata.account_id=<terminus>, so the eventual money-in event credits THIS tenant. Returns
//     { checkout_url }. When no checkout client is configured it is a clean 503.
//   - POST /api/v1/credits/webhook/<processor> — UNAUTHENTICATED (a processor authenticates by
//     signature, not Bearer). The verifier verifies + parses the event into a neutral
//     pay.CreditIntent, and a crediting intent credits the stamped billing account through
//     Provisioner.CreditWallet. The intent's opaque Reference makes a redelivery a safe no-op —
//     the seam credits exactly once. freerouter stands up NO dedup table and NO balance table; the
//     money-in leg is the linked ledger's, reached through the seam.
//
// BOUNDARY: freerouter ORCHESTRATES the processor and CALLS CreditWallet — it builds no ledger.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	frmeter "github.com/3dl-dev/freerouter/internal/meter"
	"github.com/3dl-dev/freerouter/internal/pay"
)

// webhookMaxBytes caps a webhook body (1 MB) — a signed money-in payload is small; a larger body
// is rejected 413 before any parse or signature work.
const webhookMaxBytes = 1 << 20

// CheckoutRequest is the body for POST /api/v1/credits/checkout. price_ref is the opaque
// processor-side product/price (the credit pack) to purchase — a NEUTRAL token a self-hoster maps
// to their own processor's id; product_id is accepted as a back-compat alias. customer_email
// optionally prefills the buyer's email. The account to credit is NOT taken from the body — it is
// the caller's resolved billing terminus, so a tenant can only ever top up its own wallet.
type CheckoutRequest struct {
	PriceRef      string `json:"price_ref"`
	ProductID     string `json:"product_id"` // deprecated back-compat alias for price_ref
	CustomerEmail string `json:"customer_email"`
}

// priceRef resolves the neutral price selector, accepting the legacy product_id alias when the
// neutral price_ref is absent.
func (r CheckoutRequest) priceRef() string {
	if r.PriceRef != "" {
		return r.PriceRef
	}
	return r.ProductID
}

// CheckoutResponse carries the customer-facing hosted-checkout URL the SPA redirects to.
type CheckoutResponse struct {
	CheckoutURL string `json:"checkout_url"`
}

// handleCheckout opens a Polar hosted checkout for the authenticated tenant. It resolves the
// tenant's billing terminus through the seam and stamps it as metadata.account_id, so the
// order.created webhook (verified below) credits exactly this account. When no checkout
// client is configured (POLAR_ACCESS_TOKEN unset) it degrades to a clean 503 — the rest of
// the gateway is unaffected.
func handleCheckout(m frmeter.Meter, client pay.Checkout, successURL string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		if client == nil {
			writeAPIError(w, http.StatusServiceUnavailable, "checkout unavailable: no payment processor configured")
			return
		}
		var req CheckoutRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid checkout body")
			return
		}
		if req.priceRef() == "" {
			writeAPIError(w, http.StatusBadRequest, "price_ref is required")
			return
		}

		// Resolve the tenant's billing terminus through the seam — the account Polar will
		// stamp on the order and the webhook will credit. freerouter reads balances only
		// through the meter; it never resolves tenancy itself.
		bal, err := m.Balance(r.Context(), t)
		if err != nil {
			writeMeterError(w, err)
			return
		}

		url, err := client.CreateCheckout(r.Context(), pay.CheckoutParams{
			PriceRef:      req.priceRef(),
			SuccessURL:    successURL,
			Metadata:      map[string]string{"account_id": bal.BillingAccountID},
			CustomerEmail: req.CustomerEmail,
		})
		if err != nil {
			writeAPIError(w, http.StatusBadGateway, "checkout could not be created")
			return
		}
		writeJSON(w, http.StatusOK, CheckoutResponse{CheckoutURL: url})
	}
}

// handleWebhook is the UNAUTHENTICATED money-in webhook receiver. A payment processor
// authenticates by signature (verified by the pay.WebhookVerifier), so this route lives OUTSIDE
// requireTenant. It caps the body at 1 MB, verifies + parses into a neutral pay.CreditIntent, and
// on a crediting intent credits the stamped billing account through the seam. The intent's opaque
// Reference makes a redelivery a safe no-op. The handler holds the NEUTRAL interface only — it has
// no compile-time dependency on any concrete processor.
//
// Status codes: bad signature/payload → 400; body > 1 MB → 413; an ignored event (ok=false) → 200
// (no credit); a credited or duplicate intent → 200; an internal credit failure → 500.
func handleWebhook(v pay.WebhookVerifier, p frmeter.Provisioner) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, webhookMaxBytes)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeAPIError(w, http.StatusRequestEntityTooLarge, "webhook body too large")
				return
			}
			writeAPIError(w, http.StatusBadRequest, "could not read webhook body")
			return
		}

		intent, ok, err := v.Verify(body, r.Header)
		if err != nil {
			// Signature failures and malformed bodies are both a client-side 400 — the processor
			// authenticates here, and a body that will not verify or parse is never credited.
			writeAPIError(w, http.StatusBadRequest, "invalid webhook signature or payload")
			return
		}
		if !ok {
			// A valid but non-crediting event (e.g. a pre-capture intent): acknowledged, never
			// credited before capture.
			w.WriteHeader(http.StatusOK)
			return
		}

		// Credit the stamped billing account through the seam. A redelivery carries the same
		// reference, so this is an atomic no-op the second time — no dedup table needed.
		if _, err := p.CreditWallet(r.Context(), intent.AccountID, intent.AmountMicro, intent.Reference); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "could not credit wallet")
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}
