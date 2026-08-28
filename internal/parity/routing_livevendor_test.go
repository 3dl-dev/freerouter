//go:build livevendor

// routing_livevendor_test.go is LAYER 2 of the oracle-capture routing verification
// (openrouter-parity epic #1 outcome G) — the ONE key-gated piece. Layer 1
// (routing_parity_test.go / routing_e2e_parity_test.go) proves conformance against CAPTURED
// fixtures with NO key and is the deliverable; this layer additionally checks freerouter's
// resolver against OpenRouter's LIVE served-provider decision, and therefore needs a real
// OPENROUTER_API_KEY (spend).
//
// It is GATED behind the `livevendor` build tag and is deliberately NOT part of the default
// `go test ./...` gate: it needs a real key and a live third party, and a flaky/keyed
// dependency must never gate CI (a flaky test is a broken test — CLAUDE.md rule 8). Without
// the key it SKIPS cleanly; it always COMPILES.
//
// Run it explicitly:
//
//	OPENROUTER_API_KEY=... go test -tags livevendor -run Live ./internal/parity/...
//
// What it does when armed: for a representative model it (1) reads OpenRouter's LIVE per-model
// endpoints, (2) sends a real sort:price chat and captures which provider OpenRouter served,
// then (3) builds a freerouter catalog from those SAME live endpoints and asserts freerouter's
// Resolve(sort:price) top pick is the cheapest endpoint — the strategy OpenRouter's :floor /
// sort:price documents — and compares it to OpenRouter's actually-served provider.

package parity_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/parity"
)

const liveKeyEnv = "OPENROUTER_API_KEY"

// liveRoutingModel is the model probed live. Its captured fixture is also committed, so the
// key-free Layer-1 tests already cover it.
const liveRoutingModel = "meta-llama/llama-3.3-70b-instruct"

// TestLive_ResolverMatchesOpenRouterServedProvider is the key-gated Layer-2 probe.
func TestLive_ResolverMatchesOpenRouterServedProvider(t *testing.T) {
	key := os.Getenv(liveKeyEnv)
	if key == "" {
		t.Skipf("%s unset — skipping live OpenRouter routing probe (not a CI gate)", liveKeyEnv)
	}
	client := &http.Client{Timeout: 45 * time.Second}

	// (1) Live per-model endpoints → the equivalent endpoint set both sides route over.
	fx := liveEndpoints(t, client, liveRoutingModel)
	if len(fx.Endpoints) < 2 {
		t.Fatalf("live endpoints for %s returned %d — need >=2 to test routing", liveRoutingModel, len(fx.Endpoints))
	}
	cheapestTag := oracleSortedByPriceTags(fx)[0]
	cheapestProvider := endpointByTag(fx, cheapestTag).ProviderName
	t.Logf("live: %d endpoints; cheapest-by-completion = %q (provider %q)", len(fx.Endpoints), cheapestTag, cheapestProvider)

	// (2) freerouter's PURE resolver over those SAME live endpoints must pick the cheapest.
	c := catalogFromOracle(t, fx)
	res, err := c.Resolve(catalog.RouteSpec{
		Models: []string{fx.ModelID},
		Prefs:  catalog.ProviderPrefs{Sort: "price"},
		Seed:   rseed(1),
	})
	if err != nil {
		t.Fatalf("freerouter Resolve(sort:price) over live endpoints: %v", err)
	}
	if got := res.Candidates[0].Vendor; got != cheapestTag {
		t.Fatalf("freerouter sort:price top = %q, want cheapest live endpoint %q", got, cheapestTag)
	}

	// (3) OpenRouter's LIVE served provider for the same sort:price request.
	served := liveServedProvider(t, client, key, liveRoutingModel)
	t.Logf("OpenRouter served provider = %q; freerouter would route to %q (%q)", served, cheapestTag, cheapestProvider)
	if served == "" {
		t.Skip("OpenRouter response carried no served-provider attribution — cannot compare (informational skip)")
	}
	// OpenRouter's live sort:price should also land on the cheapest provider. Availability /
	// load-balancing can occasionally divert it, so a mismatch is a soft signal (Logf), while
	// freerouter's deterministic cheapest pick is the hard assertion above.
	if !strings.EqualFold(served, cheapestProvider) {
		t.Logf("NOTE: OpenRouter served %q but the cheapest captured endpoint is %q — live availability/"+
			"load-balancing likely diverged from pure price; freerouter's deterministic sort:price pick is asserted above.", served, cheapestProvider)
	}
}

// liveEndpoints fetches OpenRouter's live per-model endpoints and parses them into the same
// EndpointsFixture shape the committed fixtures load into.
func liveEndpoints(t *testing.T, client *http.Client, modelID string) *parity.EndpointsFixture {
	t.Helper()
	url := "https://openrouter.ai/api/v1/models/" + modelID + "/endpoints"
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("User-Agent", "freerouter-parity-livevendor/1.0")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("live GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("live GET %s: status %d", url, resp.StatusCode)
	}
	var env struct {
		Data struct {
			ID        string                  `json:"id"`
			Endpoints []parity.OracleEndpoint `json:"endpoints"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("parse live endpoints: %v", err)
	}
	return &parity.EndpointsFixture{ModelID: env.Data.ID, Endpoints: env.Data.Endpoints, Raw: body}
}

// liveServedProvider POSTs a real sort:price chat to OpenRouter and returns the provider name
// OpenRouter reports it served (the top-level `provider` field on the completion). Empty if the
// response carried no attribution.
func liveServedProvider(t *testing.T, client *http.Client, key, modelID string) string {
	t.Helper()
	reqBody := map[string]any{
		"model":      modelID,
		"messages":   []map[string]any{{"role": "user", "content": "Reply with exactly: pong"}},
		"provider":   map[string]any{"sort": "price"},
		"max_tokens": 8,
	}
	b, _ := json.Marshal(reqBody)
	req, _ := http.NewRequest(http.MethodPost, "https://openrouter.ai/api/v1/chat/completions", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("live POST chat: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("live POST chat: status %d body=%s", resp.StatusCode, truncate(string(body), 300))
	}
	var out struct {
		Provider string `json:"provider"`
	}
	_ = json.Unmarshal(body, &out)
	return out.Provider
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
