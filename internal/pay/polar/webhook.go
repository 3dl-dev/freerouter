// Package polar is freerouter's CLEAN, self-owned Polar orchestration: inbound webhook
// signature verification + event parse (money-in confirmation) and an outbound hosted-
// checkout client (open a top-up session). It is a fresh freerouter copy of the Polar wire
// contract — it imports NO forge or mallcop-pro internals, so freerouter carries its own
// dependency-free understanding of Polar's HMAC scheme and checkout shape.
//
// BOUNDARY (the pay layer is not the meter): this package orchestrates Polar and yields a
// (billing-account, amount, reference) CREDIT INTENT for the caller to hand to the metering
// seam's CreditWallet. It stands up NO balance table, NO ledger, and NO webhook-dedup table:
// once-only crediting rides the seam's reference idempotency (a redelivered webhook carries
// the same reference and credits exactly once, the guard held inside the metering library's ledger CAS).
// This file verifies + parses only; the HTTP receiver and the CreditWallet call live in core.
package polar

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/3dl-dev/freerouter/internal/pay"
)

// ErrPolarSignatureInvalid wraps every webhook signature failure — wrong secret, bad
// encoding, a missing webhook-id/timestamp/signature header, or a timestamp outside the
// 300-second replay window. Callers map it (via errors.Is) to 400 Bad Request.
var ErrPolarSignatureInvalid = errors.New("polar webhook: signature invalid")

const (
	// timestampToleranceSeconds is the replay window: a webhook whose timestamp is more
	// than this many seconds from now (either direction) is rejected as a possible replay.
	timestampToleranceSeconds = 300
	// centToMicroUSD converts Polar's cents amount to µUSD (1 cent = 10,000 µUSD, 1:1 USD).
	centToMicroUSD = 10_000
)

// Verifier verifies inbound Polar webhook signatures against the base64-decoded webhook
// secret. Now is injectable for deterministic replay-window tests; nil uses time.Now.
type Verifier struct {
	secret []byte
	// Now supplies the current time for the replay-window check. Nil defaults to time.Now.
	Now func() time.Time
}

// NewVerifier builds a Verifier from the base64-encoded POLAR_WEBHOOK_SECRET. A secret that
// is empty or not valid base64 is a hard error, so a misconfigured secret fails at wiring
// time (the gateway then leaves the webhook route unmounted) rather than at first traffic.
func NewVerifier(secretBase64 string) (*Verifier, error) {
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(secretBase64))
	if err != nil {
		return nil, fmt.Errorf("polar webhook: decode secret: %w", err)
	}
	if len(decoded) == 0 {
		return nil, fmt.Errorf("polar webhook: empty webhook secret")
	}
	return &Verifier{secret: decoded}, nil
}

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

// VerifySignature checks the HMAC-SHA256 signature on a Polar webhook.
//
//	Signed content = "<webhook-id>.<webhook-timestamp>." + rawBody
//	Header webhook-signature = space-separated "v1,<base64>" entries; ANY matching entry
//	  (constant-time hmac.Equal) verifies.
//	Timestamp tolerance = 300 seconds (replay guard).
//
// Every failure wraps ErrPolarSignatureInvalid so callers can errors.Is it to a 400.
func (v *Verifier) VerifySignature(body []byte, headers http.Header) error {
	webhookID := headers.Get("webhook-id")
	if webhookID == "" {
		return fmt.Errorf("missing webhook-id header: %w", ErrPolarSignatureInvalid)
	}
	webhookTS := headers.Get("webhook-timestamp")
	if webhookTS == "" {
		return fmt.Errorf("missing webhook-timestamp header: %w", ErrPolarSignatureInvalid)
	}
	webhookSig := headers.Get("webhook-signature")
	if webhookSig == "" {
		return fmt.Errorf("missing webhook-signature header: %w", ErrPolarSignatureInvalid)
	}

	// Replay guard: reject a timestamp outside the tolerance window.
	tsUnix, err := strconv.ParseInt(webhookTS, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid webhook-timestamp: %w", ErrPolarSignatureInvalid)
	}
	if math.Abs(float64(v.now().Unix()-tsUnix)) > timestampToleranceSeconds {
		return fmt.Errorf("webhook-timestamp out of tolerance: %w", ErrPolarSignatureInvalid)
	}

	// Expected HMAC-SHA256 over "<id>.<ts>." + body.
	signedContent := webhookID + "." + webhookTS + "." + string(body)
	mac := hmac.New(sha256.New, v.secret)
	mac.Write([]byte(signedContent))
	expected := mac.Sum(nil)

	for _, entry := range strings.Fields(webhookSig) {
		if !strings.HasPrefix(entry, "v1,") {
			continue
		}
		sigBytes, err := base64.StdEncoding.DecodeString(entry[len("v1,"):])
		if err != nil {
			continue
		}
		if hmac.Equal(sigBytes, expected) {
			return nil
		}
	}
	return fmt.Errorf("no matching signature: %w", ErrPolarSignatureInvalid)
}

// Order is the parsed money-in intent for a captured Polar order: the billing account to
// credit (metadata.account_id, stamped at checkout), the amount in µUSD, and the opaque
// idempotency reference the seam uses to credit exactly once.
type Order struct {
	AccountID   string
	AmountMicro int64
	// Reference is "polar:<webhook-id>:order.created" — the once-only key. A Polar
	// redelivery carries the same webhook-id, so the reference is identical and the
	// seam's CreditWallet is an atomic no-op the second time.
	Reference string
}

// eventPayload is the top-level Polar webhook envelope.
type eventPayload struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// eventData holds the fields freerouter reads from an order. Amount is int64 (cents) to
// avoid 32-bit overflow on large credits.
type eventData struct {
	Amount   int64                  `json:"amount"`
	Metadata map[string]interface{} `json:"metadata"`
}

// HandleEvent verifies the signature, then parses the event. It acts ONLY on
// "order.created" (a captured payment): for that type it returns the Order and credit=true.
// "checkout.created" (fired at checkout intent, before capture) and any unknown type return
// credit=false with a nil error — never credit before capture. A signature failure returns
// the wrapped ErrPolarSignatureInvalid; a malformed body or an order missing
// metadata.account_id returns a non-signature error.
func (v *Verifier) HandleEvent(body []byte, headers http.Header) (order Order, credit bool, err error) {
	if err := v.VerifySignature(body, headers); err != nil {
		return Order{}, false, err
	}

	var event eventPayload
	if err := json.Unmarshal(body, &event); err != nil {
		return Order{}, false, fmt.Errorf("polar webhook: parse event: %w", err)
	}
	if event.Type != "order.created" {
		// checkout.created + unknowns: intentionally ignored (never credit before capture).
		return Order{}, false, nil
	}

	var data eventData
	if err := json.Unmarshal(event.Data, &data); err != nil {
		return Order{}, false, fmt.Errorf("polar webhook: parse order data: %w", err)
	}
	accountID, _ := data.Metadata["account_id"].(string)
	if accountID == "" {
		return Order{}, false, fmt.Errorf("polar webhook: order.created missing metadata.account_id")
	}

	webhookID := headers.Get("webhook-id")
	return Order{
		AccountID:   accountID,
		AmountMicro: data.Amount * centToMicroUSD,
		Reference:   fmt.Sprintf("polar:%s:order.created", webhookID),
	}, true, nil
}

// Verify is the PROCESSOR-NEUTRAL adapter that makes *Verifier a pay.WebhookVerifier: it runs the
// Polar-specific HandleEvent and maps its Order into a neutral pay.CreditIntent. ok=false (a
// non-crediting event) and any error are passed through unchanged, so the core handler treats a
// Polar webhook exactly like any other processor's — through the neutral seam only.
func (v *Verifier) Verify(body []byte, headers http.Header) (pay.CreditIntent, bool, error) {
	order, credit, err := v.HandleEvent(body, headers)
	if err != nil || !credit {
		return pay.CreditIntent{}, credit, err
	}
	return pay.CreditIntent{
		AccountID:   order.AccountID,
		AmountMicro: order.AmountMicro,
		Reference:   order.Reference,
	}, true, nil
}

// Compile-time proof the Polar verifier satisfies the neutral seam.
var _ pay.WebhookVerifier = (*Verifier)(nil)
