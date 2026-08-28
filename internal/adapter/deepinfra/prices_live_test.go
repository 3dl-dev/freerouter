package deepinfra

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// TestModels_LiveInfo_PricesAndContext proves discovery sources the REAL per-model list price
// and context window from DeepInfra's /models/list (not the flat curated default + 8192), and
// still falls back cleanly for a model the live catalog omits.
//
// DeepInfra quotes cents/token: cents_per_input_token 1.2e-05 → $0.12/MTok → 0.00000012 USD/tok;
// output 2.4e-05 → $0.24/MTok → 0.00000024. max_tokens 40960 is the real context window.
func TestModels_LiveInfo_PricesAndContext(t *testing.T) {
	const (
		priced   = "vendorx/priced-model-14b" // present in /models/list → live price + context
		unpriced = "vendorx/absent-model-7b"  // absent from /models/list → curated/default fallback
		embed    = "baai/bge-live-en"         // input-only (embeddings) → real input rate, completion "0"
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/openai/models", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[` +
			`{"id":"` + priced + `","object":"model"},` +
			`{"id":"` + unpriced + `","object":"model"},` +
			`{"id":"` + embed + `","object":"model"}]}`))
	})
	mux.HandleFunc("/models/list", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// `priced` (chat, in+out) and `embed` (input-only) listed; `unpriced` deliberately omitted.
		_, _ = w.Write([]byte(`[{"model_name":"` + priced + `","max_tokens":40960,` +
			`"pricing":{"type":"tokens","cents_per_input_token":1.2e-05,"cents_per_output_token":2.4e-05}},` +
			`{"model_name":"` + embed + `","max_tokens":512,` +
			`"pricing":{"type":"input_tokens","cents_per_input_token":5e-06}}]`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	a := New()
	a.BaseURL = srv.URL + "/v1/openai"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	models, err := a.Models(ctx)
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	byID := map[string]adapter.Model{}
	for _, m := range models {
		byID[m.ID] = m
	}

	// The priced model must carry DeepInfra's real live rate + context window.
	p := byID[Slug+"/"+priced]
	if p.ID == "" {
		t.Fatalf("priced model not discovered; got %d models", len(models))
	}
	if p.Pricing.Prompt != "0.00000012" || p.Pricing.Completion != "0.00000024" {
		t.Errorf("live price = prompt %q / completion %q, want 0.00000012 / 0.00000024 (from cents/token)", p.Pricing.Prompt, p.Pricing.Completion)
	}
	if p.ContextLength != 40960 || p.TopProvider.ContextLength != 40960 {
		t.Errorf("live context = %d / topProvider %d, want 40960 (real max_tokens, not the 8192 default)", p.ContextLength, p.TopProvider.ContextLength)
	}

	// The model the live catalog omits falls back to the curated/default rate + the 8192 window.
	u := byID[Slug+"/"+unpriced]
	if u.ID == "" {
		t.Fatal("unpriced model not discovered")
	}
	if u.ContextLength != defaultContextLength {
		t.Errorf("fallback context = %d, want the %d default", u.ContextLength, defaultContextLength)
	}
	if want := priceFor(unpriced); u.Pricing != want {
		t.Errorf("fallback price = %+v, want the curated/default %+v", u.Pricing, want)
	}
	if u.Pricing.Prompt == "" || u.Pricing.Prompt == "0" {
		t.Errorf("fallback price must stay non-zero (never Free-but-charged): %+v", u.Pricing)
	}

	// Input-only (embedding) model: real input rate (5e-06 cents/tok → $0.05/MTok → 0.00000005),
	// completion legitimately "0" (non-billable), and its real 512 window.
	e := byID[Slug+"/"+embed]
	if e.ID == "" {
		t.Fatal("embedding model not discovered")
	}
	if e.Pricing.Prompt != "0.00000005" || e.Pricing.Completion != "0" {
		t.Errorf("input-only price = prompt %q / completion %q, want 0.00000005 / 0", e.Pricing.Prompt, e.Pricing.Completion)
	}
	if e.ContextLength != 512 {
		t.Errorf("input-only context = %d, want 512", e.ContextLength)
	}
}
