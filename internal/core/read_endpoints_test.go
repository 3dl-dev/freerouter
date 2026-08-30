package core_test

// Behavioral handler tests for the epic-#5 READ endpoints — the counterpart to the
// oracle-shape parity tests in internal/parity. These assert routing behavior the shape
// comparison does not: multi-provider listing, 404s, stub-mode envelopes, auth gating, and
// the /activity grouping arithmetic.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// TestModelEndpoints_MultiProviderListing registers TWO vendors serving one model id and
// asserts GET /models/:a/:s/endpoints returns BOTH endpoints, each with the serving vendor's
// tag/price — the real per-model provider listing.
func TestModelEndpoints_MultiProviderListing(t *testing.T) {
	cat := fbCatalog(t,
		&fakeProvider{vendor: "vendor-a", modelID: "acme/chat", price: adapter.Pricing{Prompt: "0.000001", Completion: "0.000002"}},
		&fakeProvider{vendor: "vendor-b", modelID: "acme/chat", price: adapter.Pricing{Prompt: "0.000003", Completion: "0.000004"}},
	)
	h := core.NewHandler(core.Config{Catalog: cat})
	srv := httptest.NewServer(h)
	defer srv.Close()

	var out struct {
		Data struct {
			ID        string `json:"id"`
			Endpoints []struct {
				Tag          string `json:"tag"`
				ProviderName string `json:"provider_name"`
				ModelID      string `json:"model_id"`
				Pricing      struct {
					Prompt string `json:"prompt"`
				} `json:"pricing"`
			} `json:"endpoints"`
		} `json:"data"`
	}
	getInto(t, srv.URL+"/api/v1/models/acme/chat/endpoints", "", &out)

	if out.Data.ID != "acme/chat" {
		t.Fatalf("envelope model id = %q, want acme/chat", out.Data.ID)
	}
	if len(out.Data.Endpoints) != 2 {
		t.Fatalf("got %d endpoints, want 2 (multi-provider)", len(out.Data.Endpoints))
	}
	tags := map[string]bool{}
	for _, e := range out.Data.Endpoints {
		tags[e.Tag] = true
		if e.ModelID != "acme/chat" {
			t.Fatalf("endpoint model_id = %q, want acme/chat", e.ModelID)
		}
	}
	if !tags["vendor-a"] || !tags["vendor-b"] {
		t.Fatalf("endpoints tags = %v, want both vendor-a and vendor-b", tags)
	}
}

// TestModelEndpoints_EmitsQuantization asserts the /models/:a/:s/endpoints surface emits the
// vendor-declared quantization for an endpoint that has one, and JSON null for one that does
// not (oracle PublicEndpoint.quantization is nullable). This is the emit half of freerouter-49e:
// the adapter declares quant (fakeProvider.quant → adapter.Model.Quantization →
// catalog.buildEndpoint → Endpoint.Quantization) and the handler surfaces it.
func TestModelEndpoints_EmitsQuantization(t *testing.T) {
	cat := fbCatalog(t,
		&fakeProvider{vendor: "vendor-q", modelID: "acme/chat", quant: "fp8"},
		&fakeProvider{vendor: "vendor-u", modelID: "acme/chat"}, // no quant → null
	)
	srv := httptest.NewServer(core.NewHandler(core.Config{Catalog: cat}))
	defer srv.Close()

	var out struct {
		Data struct {
			Endpoints []struct {
				Tag          string  `json:"tag"`
				Quantization *string `json:"quantization"`
			} `json:"endpoints"`
		} `json:"data"`
	}
	getInto(t, srv.URL+"/api/v1/models/acme/chat/endpoints", "", &out)

	got := map[string]*string{}
	for _, e := range out.Data.Endpoints {
		got[e.Tag] = e.Quantization
	}
	if q, ok := got["vendor-q"]; !ok || q == nil || *q != "fp8" {
		t.Fatalf("vendor-q quantization = %v, want %q emitted", derefOr(got["vendor-q"], "<absent/nil>"), "fp8")
	}
	if q, ok := got["vendor-u"]; !ok || q != nil {
		t.Fatalf("vendor-u quantization = %v, want JSON null (unknown)", derefOr(got["vendor-u"], "<nil>"))
	}
}

// derefOr renders a *string for test failure messages: its value, or fallback when nil.
func derefOr(p *string, fallback string) string {
	if p == nil {
		return fallback
	}
	return *p
}

// TestModelEndpoints_UnknownAndStub asserts an unknown model and a stub gateway (no catalog)
// both 404 the endpoints surface rather than serving a malformed envelope.
func TestModelEndpoints_UnknownAndStub(t *testing.T) {
	cat := fbCatalog(t, &fakeProvider{vendor: "v", modelID: "acme/chat"})
	withCatalog := httptest.NewServer(core.NewHandler(core.Config{Catalog: cat}))
	defer withCatalog.Close()
	if code := statusOf(t, withCatalog.URL+"/api/v1/models/nope/missing/endpoints"); code != http.StatusNotFound {
		t.Fatalf("unknown model endpoints status = %d, want 404", code)
	}

	stub := httptest.NewServer(core.NewHandler(core.Config{}))
	defer stub.Close()
	if code := statusOf(t, stub.URL+"/api/v1/models/acme/chat/endpoints"); code != http.StatusNotFound {
		t.Fatalf("stub-mode endpoints status = %d, want 404", code)
	}
}

// TestProviders_DirectoryAndStub asserts /providers lists the distinct vendors and that a stub
// gateway serves a well-formed empty envelope (not a 404).
func TestProviders_DirectoryAndStub(t *testing.T) {
	// vendor-a serves TWO distinct models; vendor-b serves one. Author prefixes ("author-x/…")
	// deliberately DIFFER from the vendor slugs so the count can only be right if it comes from the
	// endpoint index, never an author-prefix join (freerouter-e36).
	cat := fbCatalog(t,
		&fakeProvider{vendor: "vendor-a", modelID: "author-x/m1"},
		&fakeProvider{vendor: "vendor-a", modelID: "author-y/m2"},
		&fakeProvider{vendor: "vendor-b", modelID: "author-z/m"},
	)
	srv := httptest.NewServer(core.NewHandler(core.Config{Catalog: cat}))
	defer srv.Close()

	var out struct {
		Data []struct {
			Name string `json:"name"`
			Slug string `json:"slug"`
		} `json:"data"`
	}
	getInto(t, srv.URL+"/api/v1/providers", "", &out)
	if len(out.Data) != 2 {
		t.Fatalf("providers = %+v, want 2 distinct", out.Data)
	}
	// /providers stays oracle-pure (no model_count field); the count lives on the freerouter-native
	// side endpoint, keyed by vendor slug and sourced from the endpoint index.
	var counts struct {
		Data map[string]int `json:"data"`
	}
	getInto(t, srv.URL+"/api/v1/providers/model-counts", "", &counts)
	if counts.Data["vendor-a"] != 2 || counts.Data["vendor-b"] != 1 {
		t.Fatalf("model-counts = %v, want vendor-a:2 vendor-b:1 (from the endpoint index, not the "+
			"author prefix)", counts.Data)
	}

	stub := httptest.NewServer(core.NewHandler(core.Config{}))
	defer stub.Close()
	var empty struct {
		Data []any `json:"data"`
	}
	getInto(t, stub.URL+"/api/v1/providers", "", &empty)
	if empty.Data == nil || len(empty.Data) != 0 {
		t.Fatalf("stub providers data = %v, want empty non-nil array", empty.Data)
	}
}

// TestKey_RequiresAuth asserts /key is tenant-authenticated (no bearer → 401) and returns the
// tenant's spendable balance as limit_remaining when authenticated.
func TestKey_RequiresAuth(t *testing.T) {
	f := metertest.New(t)
	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: f.Meter}))
	defer srv.Close()

	if code := statusOf(t, srv.URL+"/api/v1/key"); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /key status = %d, want 401", code)
	}

	var out struct {
		Data struct {
			Label          string   `json:"label"`
			LimitRemaining *float64 `json:"limit_remaining"`
		} `json:"data"`
	}
	getInto(t, srv.URL+"/api/v1/key", metertest.DevKey, &out)
	if out.Data.LimitRemaining == nil || *out.Data.LimitRemaining <= 0 {
		t.Fatalf("/key limit_remaining = %v, want the seeded balance (>0)", out.Data.LimitRemaining)
	}
	if out.Data.Label == "" {
		t.Fatal("/key label was empty")
	}
}

// TestActivity_GroupsAndSums records TWO metered chats for the same (model, provider, day) and
// asserts /activity folds them into ONE grouped row whose requests/tokens are the sum.
func TestActivity_GroupsAndSums(t *testing.T) {
	f := metertest.New(t)
	r1 := f.RunMeteredChat(t, metertest.DevKey, core.ChatCompletionRequest{
		Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("one")}},
	})
	f.RunMeteredChat(t, metertest.DevKey, core.ChatCompletionRequest{
		Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("two")}},
	})

	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: f.Meter}))
	defer srv.Close()

	var out core.ActivityResponse
	getInto(t, srv.URL+"/api/v1/activity", metertest.DevKey, &out)
	if len(out.Data) != 1 {
		t.Fatalf("activity rows = %d, want 1 grouped row for two same-group chats", len(out.Data))
	}
	row := out.Data[0]
	if row.Requests != 2 {
		t.Fatalf("grouped requests = %d, want 2", row.Requests)
	}
	pt := r1.Response.Usage.PromptTokens
	ct := r1.Response.Usage.CompletionTokens
	if row.PromptTokens != 2*pt || row.CompletionTokens != 2*ct {
		t.Fatalf("grouped tokens = %d/%d, want %d/%d (2x per-chat)", row.PromptTokens, row.CompletionTokens, 2*pt, 2*ct)
	}
	if row.Model != f.Model || row.ProviderName != f.Vendor {
		t.Fatalf("grouped row model/provider = %q/%q, want %q/%q", row.Model, row.ProviderName, f.Model, f.Vendor)
	}
}

// ── helpers ──────────────────────────────────────────────────────────────────────────

func getInto(t *testing.T, url, bearer string, v any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", url, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
}

func statusOf(t *testing.T, url string) int {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}
