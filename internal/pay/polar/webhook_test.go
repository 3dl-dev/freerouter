package polar

// Unit tests for the clean freerouter Polar webhook verify + parse:
//   - a correctly-signed body verifies; bad signature / missing header / stale timestamp
//     (>300s) all fail with ErrPolarSignatureInvalid;
//   - order.created parses to (account_id, amountMicro) with the once-only reference;
//   - checkout.created and unknown types are ignored (no credit).

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"
)

// testSecretRaw is the raw HMAC key; the Verifier is built from its base64 form (the
// POLAR_WEBHOOK_SECRET shape).
var testSecretRaw = []byte("polar-webhook-test-secret-0123456789")

func testSecretB64() string { return base64.StdEncoding.EncodeToString(testSecretRaw) }

// sign produces a valid space-separated "v1,<base64>" signature over "<id>.<ts>." + body.
func sign(secret []byte, id, ts string, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(id + "." + ts + "." + string(body)))
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// signedHeaders builds the three Polar headers for a body at timestamp ts.
func signedHeaders(secret []byte, id string, ts time.Time, body []byte) http.Header {
	tsStr := strconv.FormatInt(ts.Unix(), 10)
	h := http.Header{}
	h.Set("webhook-id", id)
	h.Set("webhook-timestamp", tsStr)
	h.Set("webhook-signature", sign(secret, id, tsStr, body))
	return h
}

func newTestVerifier(t *testing.T) *Verifier {
	t.Helper()
	v, err := NewVerifier(testSecretB64())
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	return v
}

func TestNewVerifierRejectsBadSecret(t *testing.T) {
	if _, err := NewVerifier("!!!not-base64!!!"); err == nil {
		t.Fatal("NewVerifier accepted non-base64 secret, want error")
	}
	if _, err := NewVerifier(""); err == nil {
		t.Fatal("NewVerifier accepted empty secret, want error")
	}
}

func TestVerifySignatureGolden(t *testing.T) {
	v := newTestVerifier(t)
	body := []byte(`{"type":"order.created","data":{"amount":500,"metadata":{"account_id":"tenant-x"}}}`)
	hdr := signedHeaders(testSecretRaw, "wh_123", time.Now(), body)

	if err := v.VerifySignature(body, hdr); err != nil {
		t.Fatalf("correctly-signed body failed to verify: %v", err)
	}
}

func TestVerifySignatureFailures(t *testing.T) {
	v := newTestVerifier(t)
	body := []byte(`{"type":"order.created","data":{"amount":500,"metadata":{"account_id":"tenant-x"}}}`)

	t.Run("bad signature", func(t *testing.T) {
		hdr := signedHeaders(testSecretRaw, "wh_123", time.Now(), body)
		hdr.Set("webhook-signature", sign([]byte("the-wrong-secret"), "wh_123", hdr.Get("webhook-timestamp"), body))
		if err := v.VerifySignature(body, hdr); !errors.Is(err, ErrPolarSignatureInvalid) {
			t.Fatalf("bad signature err = %v, want ErrPolarSignatureInvalid", err)
		}
	})

	t.Run("tampered body", func(t *testing.T) {
		hdr := signedHeaders(testSecretRaw, "wh_123", time.Now(), body)
		if err := v.VerifySignature([]byte(`{"tampered":true}`), hdr); !errors.Is(err, ErrPolarSignatureInvalid) {
			t.Fatalf("tampered body err = %v, want ErrPolarSignatureInvalid", err)
		}
	})

	t.Run("missing webhook-id", func(t *testing.T) {
		hdr := signedHeaders(testSecretRaw, "wh_123", time.Now(), body)
		hdr.Del("webhook-id")
		if err := v.VerifySignature(body, hdr); !errors.Is(err, ErrPolarSignatureInvalid) {
			t.Fatalf("missing webhook-id err = %v, want ErrPolarSignatureInvalid", err)
		}
	})

	t.Run("missing webhook-signature", func(t *testing.T) {
		hdr := signedHeaders(testSecretRaw, "wh_123", time.Now(), body)
		hdr.Del("webhook-signature")
		if err := v.VerifySignature(body, hdr); !errors.Is(err, ErrPolarSignatureInvalid) {
			t.Fatalf("missing webhook-signature err = %v, want ErrPolarSignatureInvalid", err)
		}
	})

	t.Run("stale timestamp beyond 300s", func(t *testing.T) {
		stale := time.Now().Add(-301 * time.Second)
		hdr := signedHeaders(testSecretRaw, "wh_123", stale, body)
		if err := v.VerifySignature(body, hdr); !errors.Is(err, ErrPolarSignatureInvalid) {
			t.Fatalf("stale timestamp err = %v, want ErrPolarSignatureInvalid", err)
		}
	})

	t.Run("timestamp inside tolerance verifies", func(t *testing.T) {
		fresh := time.Now().Add(-299 * time.Second)
		hdr := signedHeaders(testSecretRaw, "wh_123", fresh, body)
		if err := v.VerifySignature(body, hdr); err != nil {
			t.Fatalf("in-tolerance timestamp failed to verify: %v", err)
		}
	})
}

func TestHandleEventOrderCreated(t *testing.T) {
	v := newTestVerifier(t)
	body := []byte(`{"type":"order.created","data":{"amount":500,"metadata":{"account_id":"tenant-x"}}}`)
	hdr := signedHeaders(testSecretRaw, "wh_abc", time.Now(), body)

	order, credit, err := v.HandleEvent(body, hdr)
	if err != nil {
		t.Fatalf("HandleEvent: %v", err)
	}
	if !credit {
		t.Fatal("order.created did not yield a credit intent")
	}
	if order.AccountID != "tenant-x" {
		t.Fatalf("account = %q, want tenant-x", order.AccountID)
	}
	// 500 cents × 10_000 = 5_000_000 µUSD ($5.00).
	if order.AmountMicro != 5_000_000 {
		t.Fatalf("amountMicro = %d, want 5_000_000", order.AmountMicro)
	}
	if order.Reference != "polar:wh_abc:order.created" {
		t.Fatalf("reference = %q, want polar:wh_abc:order.created", order.Reference)
	}
}

func TestHandleEventIgnoresNonCapture(t *testing.T) {
	v := newTestVerifier(t)
	for _, typ := range []string{"checkout.created", "subscription.updated", "totally.unknown"} {
		t.Run(typ, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"type":%q,"data":{"amount":500,"metadata":{"account_id":"tenant-x"}}}`, typ))
			hdr := signedHeaders(testSecretRaw, "wh_ignore", time.Now(), body)
			order, credit, err := v.HandleEvent(body, hdr)
			if err != nil {
				t.Fatalf("HandleEvent(%s): %v", typ, err)
			}
			if credit {
				t.Fatalf("%s yielded a credit intent (%+v), want ignored", typ, order)
			}
		})
	}
}

func TestHandleEventOrderMissingAccountID(t *testing.T) {
	v := newTestVerifier(t)
	body := []byte(`{"type":"order.created","data":{"amount":500,"metadata":{}}}`)
	hdr := signedHeaders(testSecretRaw, "wh_noacct", time.Now(), body)
	if _, credit, err := v.HandleEvent(body, hdr); err == nil || credit {
		t.Fatalf("order without account_id: credit=%v err=%v, want no-credit error", credit, err)
	}
}

func TestHandleEventRejectsBadSignature(t *testing.T) {
	v := newTestVerifier(t)
	body := []byte(`{"type":"order.created","data":{"amount":500,"metadata":{"account_id":"tenant-x"}}}`)
	hdr := signedHeaders(testSecretRaw, "wh_123", time.Now(), body)
	hdr.Set("webhook-signature", "v1,AAAA")
	if _, _, err := v.HandleEvent(body, hdr); !errors.Is(err, ErrPolarSignatureInvalid) {
		t.Fatalf("HandleEvent bad sig err = %v, want ErrPolarSignatureInvalid", err)
	}
}
