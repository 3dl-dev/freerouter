package pay

// processor.go defines freerouter's PROCESSOR-NEUTRAL payment seam: the thin, freerouter-owned
// interfaces over "move real money in" and "move real money out". They carry NO processor
// vocabulary (no Polar/Stripe types, no cents, no HMAC scheme) — a concrete processor lives in a
// sibling package (internal/pay/polar is the ONLY shipped one) and IMPLEMENTS these. The core
// handler and the payout orchestrator hold ONLY these interfaces, so a self-hoster can substitute
// their own processor (or none) without touching core.
//
// BOUNDARY (the pay layer is not the meter): these seams move EXTERNAL money and yield a NEUTRAL
// credit intent for the caller to hand to the metering seam's CreditWallet. They stand up NO
// balance table, NO ledger, and NO tenant model — that belongs to the in-repo metering library,
// reached through the meter seam.
// This capability lives OFF the frmeter.Provisioner (conformance S-5 forbids a payment-processor
// method on the ledger seam); it is isolated here in internal/pay.

import (
	"context"
	"net/http"
)

// CheckoutParams is one hosted-checkout request in PROCESSOR-NEUTRAL terms. PriceRef is an opaque
// processor-side product/price identifier (a self-hoster maps it to their own processor's id);
// freerouter treats it as a bare token and never interprets it. Metadata is attached to the
// checkout and propagated by the processor onto the resulting money-in event — freerouter stamps
// Metadata["account_id"] with the caller's billing terminus so the webhook credits that account.
type CheckoutParams struct {
	// PriceRef is the opaque processor-side product/price to purchase (Polar calls it a product
	// id; another processor may call it a price id). It is neutral: just a string the processor
	// understands.
	PriceRef string
	// SuccessURL is where the processor redirects the buyer after payment. Empty is legal.
	SuccessURL string
	// Metadata rides onto the resulting money-in event; freerouter stamps account_id here.
	Metadata map[string]string
	// CustomerEmail optionally prefills the buyer's email at checkout. Empty is legal.
	CustomerEmail string
}

// Checkout opens a hosted checkout session and returns the customer-facing checkout URL. The core
// handler holds THIS interface (never a concrete processor type); a nil Checkout means checkout is
// unconfigured and the endpoint degrades to a clean 503.
type Checkout interface {
	CreateCheckout(ctx context.Context, p CheckoutParams) (checkoutURL string, err error)
}

// Payout is the money-OUT capability: transfer amountMicro µUSD to an external destination,
// idempotent on idempotencyKey (the processor's own idempotency guarantee, so a retried transfer
// of the same payout can never double-send even after a crash re-drive). It returns the
// processor's own transfer id on success. This interface is the ONLY place the external-transfer
// capability lives; it is NEVER added to frmeter.Provisioner (S-5).
type Payout interface {
	Transfer(ctx context.Context, destination string, amountMicro int64, idempotencyKey string) (transferID string, err error)
}

// CreditIntent is a PROCESSOR-NEUTRAL money-in event: the billing account to credit (resolved from
// the checkout metadata), the amount in µUSD, and the opaque idempotency reference the meter seam
// uses to credit exactly once (a redelivered webhook carries the same reference and is an atomic
// no-op the second time). A WebhookVerifier maps its processor-specific event into this shape.
type CreditIntent struct {
	AccountID   string
	AmountMicro int64
	Reference   string
}

// WebhookVerifier verifies an inbound money-in webhook (signature/authenticity) and parses it into
// a neutral CreditIntent. ok=false means "a valid but non-crediting event — ignore it" (e.g. a
// pre-capture intent), returned with a nil error. A signature/parse failure returns a non-nil
// error. The core handler holds THIS interface (never a concrete verifier); a nil WebhookVerifier
// means the webhook route is absent.
type WebhookVerifier interface {
	Verify(body []byte, headers http.Header) (intent CreditIntent, ok bool, err error)
}
