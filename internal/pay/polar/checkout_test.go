package polar

// The live HTTPCheckoutClient is exercised against a MOCK Polar base (httptest), proving the
// POST {apiBase}/v1/checkouts/ shape, Bearer auth, and metadata passthrough without a real
// Polar call. Only the network host is stubbed — the request construction is the real code.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/3dl-dev/freerouter/internal/pay"
)

func TestHTTPCheckoutClientCreateCheckout(t *testing.T) {
	var gotAuth string
	var gotPath string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"url": "https://checkout.polar.sh/abc"})
	}))
	defer srv.Close()

	c := NewHTTPCheckoutClient(srv.URL, "tok-123")
	url, err := c.CreateCheckout(context.Background(), pay.CheckoutParams{
		PriceRef:      "prod_x",
		SuccessURL:    "https://app/welcome",
		Metadata:      map[string]string{"account_id": "tenant-x"},
		CustomerEmail: "buyer@example.com",
	})
	if err != nil {
		t.Fatalf("CreateCheckout: %v", err)
	}
	if url != "https://checkout.polar.sh/abc" {
		t.Fatalf("url = %q, want the mock checkout url", url)
	}
	if gotPath != "/v1/checkouts/" {
		t.Fatalf("path = %q, want /v1/checkouts/", gotPath)
	}
	if gotAuth != "Bearer tok-123" {
		t.Fatalf("auth = %q, want Bearer tok-123", gotAuth)
	}
	md, _ := gotBody["metadata"].(map[string]any)
	if md["account_id"] != "tenant-x" {
		t.Fatalf("metadata.account_id = %v, want tenant-x", md["account_id"])
	}
	if gotBody["customer_email"] != "buyer@example.com" {
		t.Fatalf("customer_email = %v, want buyer@example.com", gotBody["customer_email"])
	}
}

func TestHTTPCheckoutClientPropagatesUpstreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad product", http.StatusUnprocessableEntity)
	}))
	defer srv.Close()

	c := NewHTTPCheckoutClient(srv.URL, "tok-123")
	if _, err := c.CreateCheckout(context.Background(), pay.CheckoutParams{PriceRef: "nope"}); err == nil {
		t.Fatal("CreateCheckout succeeded on a 422, want error")
	}
}
