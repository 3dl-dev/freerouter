package core_test

// Ground-source integration test for the BYOK surface (freerouter epic #9), driven over a
// REAL gateway wired to the linked metering library (nothing mocked at the meter boundary;
// only the provider upstream is a stand-in). It proves the full loop:
//
//   1. AUTH — POST and GET /api/v1/byok both require a tenant (401 unauthenticated).
//   2. REGISTER — a tenant registers its OWN provider secret for a vendor; the response
//      NEVER echoes the secret (C-19).
//   3. LIST — GET /api/v1/byok lists the vendor NAME (never the secret, C-19).
//   4. EGRESS — a subsequent metered chat to that vendor resolves the BYO credential: the
//      BYO secret rides out to the provider and the operator secret does NOT, and the settled
//      usage records is_byok=true.
//   5. MONEY SEMANTICS — the consumer's sub-wallet IS still debited the full list price even
//      under BYOK (metered-for-observability; is_byok=true). This asserts freerouter's CURRENT
//      policy precisely; whether BYOK egress should settle at zero operator cost is an
//      operator-reserved decision (see the report / rd item), NOT guessed here.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/provision"
)

// byokServer wires a REAL gateway over the fixture's linked meter + catalog + a self-serve
// provisioner (which carries the BYOK write/list seam), the same way cmd/e2egateway composes
// the metered marketplace gateway.
func byokServer(t *testing.T, f *metertest.Fixture) *httptest.Server {
	t.Helper()
	cat := f.Catalog(t)
	price, ok := cat.PriceSource().Price(f.Model)
	if !ok {
		t.Fatalf("catalog has no price for %q", f.Model)
	}
	f.Runtime.SetPrice(f.Model, price)
	prov := provision.NewDev(f.Runtime, f.Meter)
	srv := httptest.NewServer(core.NewHandler(core.Config{
		Meter:       f.Meter,
		Catalog:     cat,
		Provisioner: prov,
	}))
	t.Cleanup(srv.Close)
	return srv
}

func doReq(t *testing.T, srv *httptest.Server, method, path, bearer string, body any) (*http.Response, string) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, srv.URL+path, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(raw)
}

func TestBYOKSurface(t *testing.T) {
	const byoSecret = "sk-tenant-byo-secret-abc123"

	f := metertest.New(t) // vendor "openai", model "gpt-x", operator secret "sk-operator-secret"
	srv := byokServer(t, f)

	// ── 1. AUTH: both endpoints require a tenant. ──
	if resp, _ := doReq(t, srv, http.MethodGet, "/api/v1/byok", "", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth GET /byok = %d, want 401", resp.StatusCode)
	}
	if resp, _ := doReq(t, srv, http.MethodPost, "/api/v1/byok", "", core.BYOKRequest{Vendor: f.Vendor, Key: byoSecret}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth POST /byok = %d, want 401", resp.StatusCode)
	}

	// A missing vendor / key is a 400.
	if resp, _ := doReq(t, srv, http.MethodPost, "/api/v1/byok", f.Dev1.Bearer, core.BYOKRequest{Key: byoSecret}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST /byok missing vendor = %d, want 400", resp.StatusCode)
	}
	if resp, _ := doReq(t, srv, http.MethodPost, "/api/v1/byok", f.Dev1.Bearer, core.BYOKRequest{Vendor: f.Vendor}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST /byok missing key = %d, want 400", resp.StatusCode)
	}

	// ── 2. REGISTER: the tenant registers its own secret for the vendor. ──
	resp, body := doReq(t, srv, http.MethodPost, "/api/v1/byok", f.Dev1.Bearer, core.BYOKRequest{Vendor: f.Vendor, Key: byoSecret})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /byok = %d, want 201; body=%s", resp.StatusCode, body)
	}
	if strings.Contains(body, byoSecret) {
		t.Fatalf("C-19 VIOLATION: POST /byok response echoed the secret: %s", body)
	}
	var reg core.BYOKResponse
	if err := json.Unmarshal([]byte(body), &reg); err != nil {
		t.Fatalf("decode POST /byok: %v", err)
	}
	if reg.Data.Vendor != f.Vendor || !reg.Data.Configured || !reg.Data.IsBYOK {
		t.Fatalf("POST /byok data = %+v, want vendor=%q configured=true is_byok=true", reg.Data, f.Vendor)
	}

	// ── 3. LIST: the vendor NAME is listed, never the secret (C-19). ──
	resp, body = doReq(t, srv, http.MethodGet, "/api/v1/byok", f.Dev1.Bearer, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /byok = %d, want 200; body=%s", resp.StatusCode, body)
	}
	if strings.Contains(body, byoSecret) {
		t.Fatalf("C-19 VIOLATION: GET /byok leaked the secret: %s", body)
	}
	var list core.BYOKListResponse
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("decode GET /byok: %v", err)
	}
	if len(list.Data) != 1 || list.Data[0].Vendor != f.Vendor || !list.Data[0].Configured {
		t.Fatalf("GET /byok data = %+v, want exactly [{vendor:%q configured:true}]", list.Data, f.Vendor)
	}

	// ── 4. EGRESS: a metered chat now resolves the BYO credential. ──
	balanceBefore := f.TerminusBalanceMicro(t)
	f.Upstream.PromptTokens, f.Upstream.CompletionTokens = 1000, 500
	chatBody := core.ChatCompletionRequest{
		Model:    f.Model,
		Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("hello byok metered world")}},
	}
	resp, body = doReq(t, srv, http.MethodPost, "/api/v1/chat/completions", f.Dev1.Bearer, chatBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("metered chat = %d, want 200; body=%s", resp.StatusCode, body)
	}

	// The BYO secret rode out to the provider; the operator secret did NOT.
	if got := f.Upstream.LastAuthorization(); got != "Bearer "+byoSecret {
		t.Fatalf("egress Authorization = %q, want %q (BYO secret must reach egress, operator must not)", got, "Bearer "+byoSecret)
	}
	if strings.Contains(f.Upstream.LastAuthorization(), metertest.OperatorSecret) {
		t.Fatalf("egress used the operator secret %q despite a registered BYO key", metertest.OperatorSecret)
	}

	// The settled usage records is_byok=true.
	var chatResp struct {
		Usage struct {
			IsBYOK bool    `json:"is_byok"`
			Cost   float64 `json:"cost"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(body), &chatResp); err != nil {
		t.Fatalf("decode chat response: %v", err)
	}
	if !chatResp.Usage.IsBYOK {
		t.Fatalf("settled usage is_byok=false, want true (a BYO-credentialed egress must settle is_byok=true); body=%s", body)
	}

	// ── 5. MONEY SEMANTICS (current policy, precisely asserted): BYOK egress is STILL metered
	//       at list price — the consumer's billing terminus is debited the full settled cost,
	//       with is_byok=true recorded for observability. Whether BYOK should instead settle at
	//       zero operator cost (OpenRouter charges a 5% surcharge) is an OPERATOR-RESERVED
	//       policy decision, flagged in the report — not decided here.
	balanceAfter := f.TerminusBalanceMicro(t)
	wantCost := f.CostMicro(1000, 500)
	if got := balanceBefore - balanceAfter; got != wantCost {
		t.Fatalf("BYOK debit = %d µUSD, want %d (current policy: BYOK metered at full list price). If this changed, the money-semantics policy was altered — reconcile the report/rd item.", got, wantCost)
	}
	if wantCost <= 0 {
		t.Fatalf("test misconfigured: expected a positive settled cost, got %d", wantCost)
	}
}
