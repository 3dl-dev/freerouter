package polar

// checkout.go is freerouter's outbound Polar hosted-checkout seam: open a checkout session
// that, once paid, fires the order.created webhook this package also verifies. It is a clean
// freerouter port of the checkout wire shape (POST {apiBase}/v1/checkouts/, Bearer token,
// {products, success_url, metadata, customer_email}) — no forge/mallcop-pro import.
//
// The SEAM the core handler holds is the PROCESSOR-NEUTRAL pay.Checkout; HTTPCheckoutClient is
// Polar's live implementation of it (a FAKE stands in for tests). freerouter stamps
// metadata.account_id at checkout so Polar propagates it onto the order, and the webhook credits
// THAT billing terminus.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/3dl-dev/freerouter/internal/pay"
)

// DefaultAPIBase is the production Polar API host, used when POLAR_API_BASE is unset. Tests
// override it to a local httptest mock.
const DefaultAPIBase = "https://api.polar.sh"

// HTTPCheckoutClient is Polar's live pay.Checkout: it POSTs {apiBase}/v1/checkouts/ with a
// Bearer POLAR_ACCESS_TOKEN. It is constructed only when the access token is configured; the
// gateway leaves cfg.Checkout nil otherwise so the endpoint degrades to a clean 503.
type HTTPCheckoutClient struct {
	APIBase    string
	Token      string
	HTTPClient *http.Client
}

// NewHTTPCheckoutClient builds a live checkout client. apiBase defaults to DefaultAPIBase
// when empty; the HTTP client carries a 15s timeout.
func NewHTTPCheckoutClient(apiBase, token string) *HTTPCheckoutClient {
	base := strings.TrimSpace(apiBase)
	if base == "" {
		base = DefaultAPIBase
	}
	return &HTTPCheckoutClient{
		APIBase:    strings.TrimRight(base, "/"),
		Token:      token,
		HTTPClient: &http.Client{Timeout: 15 * time.Second},
	}
}

// CreateCheckout opens a Polar hosted checkout for the neutral PriceRef (mapped to Polar's
// products array) and returns the customer-facing URL. metadata (incl. account_id) rides onto the
// resulting order so the webhook tops up the correct billing terminus.
func (c *HTTPCheckoutClient) CreateCheckout(ctx context.Context, p pay.CheckoutParams) (string, error) {
	payload := map[string]any{
		"products":    []string{p.PriceRef},
		"success_url": p.SuccessURL,
	}
	if len(p.Metadata) > 0 {
		payload["metadata"] = p.Metadata
	}
	if p.CustomerEmail != "" {
		payload["customer_email"] = p.CustomerEmail
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("polar checkout: marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.APIBase+"/v1/checkouts/", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("polar checkout: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")

	hc := c.HTTPClient
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("polar checkout: request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", fmt.Errorf("polar checkout: status %d: %s", resp.StatusCode, string(snippet))
	}

	var out struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("polar checkout: decode response: %w", err)
	}
	if out.URL == "" {
		return "", fmt.Errorf("polar checkout: response carried no url")
	}
	return out.URL, nil
}

// Compile-time proof the live client satisfies the neutral seam.
var _ pay.Checkout = (*HTTPCheckoutClient)(nil)
