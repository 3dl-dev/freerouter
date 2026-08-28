package core_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// provider_fidelity_test.go proves routing-engine outcome F: the actually-served provider is
// surfaced on the response (non-stream + stream terminal chunk) and echoed by GET /generation,
// and usage.cost is the SERVED endpoint's real cost after a fallback. The served-provider
// indicator is the `freerouter_metadata` field (ChatResult / ChatStreamChunk) — its
// endpoints.available[selected].provider names the endpoint that served. It reuses the
// fallback_test.go fixtures (fbEnv, fakeProvider, fbBody, fbPost, primary/backup vendors+prices).

// selectedProvider returns the served vendor from an freerouter_metadata block — the endpoint
// marked selected — mirroring how a real client reads the served endpoint off the oracle field.
func selectedProvider(t *testing.T, m *core.FreeRouterMetadata) string {
	t.Helper()
	if m == nil {
		t.Fatal("response carried no freerouter_metadata (served-provider indicator absent)")
	}
	var sel string
	nSelected := 0
	for _, e := range m.Endpoints.Available {
		if e.Selected {
			sel = e.Provider
			nSelected++
		}
	}
	if nSelected != 1 {
		t.Fatalf("freerouter_metadata marked %d endpoints selected, want exactly 1: %+v", nSelected, m.Endpoints.Available)
	}
	return sel
}

// TestProviderFidelity_NonStream_ServedProviderAndCost: primary 429s, backup serves. The
// non-stream response's freerouter_metadata names BACKUP as the served endpoint (selected),
// reports strategy=fallback, and usage.cost is BACKUP's price (the served endpoint's, not the
// primary's) — outcome F's non-stream served-provider + real-cost bar.
func TestProviderFidelity_NonStream_ServedProviderAndCost(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor,
		chatErr: adapter.NewProviderError(primaryVendor, http.StatusTooManyRequests, errors.New("rate limited"))}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)

	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	resp := fbPost(t, srv, fbBody([]string{primaryVendor, backupVendor}, nil, false, nil))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (backup served)", resp.StatusCode)
	}

	var out struct {
		Usage struct {
			Cost float64 `json:"cost"`
		} `json:"usage"`
		FreeRouterMetadata *core.FreeRouterMetadata `json:"freerouter_metadata"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode chat response: %v", err)
	}

	// The served-provider indicator names the endpoint that ACTUALLY served (backup).
	if got := selectedProvider(t, out.FreeRouterMetadata); got != backupVendor {
		t.Fatalf("freerouter_metadata served provider = %q, want %q (backup served after primary 429)", got, backupVendor)
	}
	if out.FreeRouterMetadata.Strategy != "fallback" {
		t.Fatalf("strategy = %q, want %q (a non-primary endpoint served)", out.FreeRouterMetadata.Strategy, "fallback")
	}
	if out.FreeRouterMetadata.Attempt != 2 {
		t.Fatalf("attempt = %d, want 2 (backup was the second candidate)", out.FreeRouterMetadata.Attempt)
	}
	if out.FreeRouterMetadata.Endpoints.Total != 2 {
		t.Fatalf("endpoints.total = %d, want 2 (both candidates resolved)", out.FreeRouterMetadata.Endpoints.Total)
	}
	// Real cost: the SERVED endpoint's (backup's) price, not the primary's.
	if want := costUSD(backupPrice); out.Usage.Cost != want {
		t.Fatalf("usage.cost = %v, want %v (served backup's price, not primary's %v)", out.Usage.Cost, want, costUSD(primaryPrice))
	}
}

// TestProviderFidelity_NonStream_PrimaryServed_Direct is the mirror: when the primary serves,
// the metadata names PRIMARY (selected) and reports strategy=direct — the indicator tracks the
// actual winner, not a fixed candidate.
func TestProviderFidelity_NonStream_PrimaryServed_Direct(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)

	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()
	resp := fbPost(t, srv, fbBody([]string{primaryVendor, backupVendor}, nil, false, nil))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var out struct {
		FreeRouterMetadata *core.FreeRouterMetadata `json:"freerouter_metadata"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got := selectedProvider(t, out.FreeRouterMetadata); got != primaryVendor {
		t.Fatalf("served provider = %q, want %q (primary served)", got, primaryVendor)
	}
	if out.FreeRouterMetadata.Strategy != "direct" {
		t.Fatalf("strategy = %q, want %q (primary served on first attempt)", out.FreeRouterMetadata.Strategy, "direct")
	}
}

// TestProviderFidelity_Stream_TerminalCarriesServedProvider: primary's stream dies before any
// content, backup serves. The terminal (usage-bearing) chunk carries freerouter_metadata naming
// BACKUP as the served endpoint — so a streaming client learns the served endpoint too.
func TestProviderFidelity_Stream_TerminalCarriesServedProvider(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, streamFn: streamFailBeforeContent(primaryVendor, 503)}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)

	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()
	resp := fbPost(t, srv, fbBody([]string{primaryVendor, backupVendor}, nil, true, nil))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	chunks := readSSEChunks(t, resp.Body)
	var final *core.ChatCompletionChunk
	for i := range chunks {
		if chunks[i].Usage != nil {
			final = &chunks[i]
		}
		// A content chunk must NOT carry the served-provider metadata — it rides only the terminal.
		if chunks[i].Usage == nil && chunks[i].FreeRouterMetadata != nil {
			t.Fatalf("a content chunk carried freerouter_metadata; it belongs only on the terminal chunk")
		}
	}
	if final == nil {
		t.Fatal("no terminal usage chunk")
	}
	if got := selectedProvider(t, final.FreeRouterMetadata); got != backupVendor {
		t.Fatalf("terminal chunk served provider = %q, want %q (backup served the stream)", got, backupVendor)
	}
	if final.FreeRouterMetadata.Strategy != "fallback" {
		t.Fatalf("terminal chunk strategy = %q, want fallback", final.FreeRouterMetadata.Strategy)
	}
}

// TestProviderFidelity_Generation_EchoesServedEndpoint: after a fallback (primary 429 → backup
// serves), GET /generation?id= echoes BACKUP as provider_name — the recorded event's provider is
// the SERVED vendor (Settle records Usage.Vendor = ep.Vendor). No metering re-plumbing; a pure
// read of the linked ledger through the seam.
func TestProviderFidelity_Generation_EchoesServedEndpoint(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor,
		chatErr: adapter.NewProviderError(primaryVendor, http.StatusTooManyRequests, errors.New("rate limited"))}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)

	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()
	resp := fbPost(t, srv, fbBody([]string{primaryVendor, backupVendor}, nil, false, nil))
	var out struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	resp.Body.Close()
	if out.ID == "" {
		t.Fatal("response carried no completion/generation id")
	}

	// Read the generation back through the seam: provider_name is the SERVED endpoint (backup),
	// and total_cost is backup's real settled cost.
	gen := getJSON[core.GenerationResponse](t, srv.URL+"/api/v1/generation?id="+out.ID, metertest.DevKey)
	if gen.Data.ProviderName == nil || *gen.Data.ProviderName != backupVendor {
		t.Fatalf("/generation provider_name = %v, want %q (the endpoint that served after fallback)", gen.Data.ProviderName, backupVendor)
	}
	if want := costUSD(backupPrice); gen.Data.TotalCost != want {
		t.Fatalf("/generation total_cost = %v, want %v (served backup's price)", gen.Data.TotalCost, want)
	}
}
