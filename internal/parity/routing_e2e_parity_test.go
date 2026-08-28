package parity_test

// routing_e2e_parity_test.go RE-ANCHORS a routing end-to-end to ORACLE-DERIVED truth
// (openrouter-parity epic #1 outcome G, item 3). It drives the REAL metered core handler as an
// actual user: a POST /v1/chat/completions with provider:{sort:"price"} over a TWO-endpoint
// catalog whose two vendors + prices are taken from a captured OpenRouter endpoints fixture (the
// cheapest and a dearer real provider for a real model). It then asserts, against the linked
// metering ledger:
//   - the CHEAPER vendor is the one that actually served (the pricier fake is never called), and
//   - its price is what settled: response.usage.cost == the cheaper endpoint's cost, and
//   - GET /generation?id=<completion id>.provider_name == the cheaper vendor.
//
// PROVIDER-ATTRIBUTION DEPENDENCY (outcome F): the served provider is asserted via the
// /generation read (GenerationData.provider_name) + the settled usage.cost — NOT via a `provider`
// field on the chat response, because outcome F (which adds response.provider) is not on main in
// this lane. When F lands, add a direct `response.provider == cheaper vendor` assertion here.
//
// The truth is the captured fixture: the two vendors, their prices, and therefore the expected
// winner are all derived from real OpenRouter data, not hand-written.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/parity"
)

// e2eModel is the captured model whose real providers drive the e2e. It has many endpoints with
// a wide price spread, so cheapest-vs-dearest is unambiguous.
const e2eModel = "meta-llama/llama-3.3-70b-instruct"

// e2eFake is a scripted adapter.Provider that egresses nowhere: it returns a canned OpenAI
// completion with fixed token counts (so the settled cost is deterministic) and counts its calls
// so the test can prove which endpoint actually served. It meters nothing — a pure translator.
type e2eFake struct {
	vendor  string
	pricing adapter.Pricing
	pt, ct  int
	calls   int
}

func (p *e2eFake) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:         p.vendor,
		Auth:         adapter.Auth{Scheme: "bearer"},
		OpenAICompat: adapter.OpenAICompat{ChatCompletionsPath: "/v1/chat/completions", Streaming: "sse"},
	}
}
func (p *e2eFake) Models(context.Context) ([]adapter.Model, error) {
	return []adapter.Model{{ID: e2eModel, Name: e2eModel, ContextLength: 131072, Pricing: p.pricing}}, nil
}
func (p *e2eFake) Chat(context.Context, adapter.ChatRequest) (adapter.ChatResponse, error) {
	p.calls++
	return adapter.ChatResponse{
		ID:     "e2e-fake",
		Object: "chat.completion",
		Model:  e2eModel,
		Choices: []adapter.Choice{{
			Index:        0,
			Message:      adapter.Message{Role: "assistant", Content: adapter.TextContent("hello from " + p.vendor)},
			FinishReason: "stop",
		}},
		Usage: &adapter.Usage{PromptTokens: p.pt, CompletionTokens: p.ct, TotalTokens: p.pt + p.ct},
	}, nil
}
func (p *e2eFake) ChatStream(context.Context, adapter.ChatRequest, func(adapter.ChatChunk) error) error {
	return nil
}

func TestRoutingE2E_SortPrice_ServesCheapestCapturedVendor(t *testing.T) {
	fx, err := parity.LoadEndpoints(e2eModel)
	if err != nil {
		t.Fatalf("load endpoints %q: %v", e2eModel, err)
	}
	// Derive the two vendors + prices from the captured fixture: the cheapest endpoint (what
	// sort:price MUST pick) and the dearest (which must NOT be called).
	byPrice := oracleSortedByPriceTags(fx)
	cheapTag := byPrice[0]
	dearTag := byPrice[len(byPrice)-1]
	cheap := endpointByTag(fx, cheapTag)
	dear := endpointByTag(fx, dearTag)
	if oraclePerMTok(cheap.Pricing.Completion) >= oraclePerMTok(dear.Pricing.Completion) {
		t.Fatalf("fixture has no price spread: cheap %s completion=%s, dear %s completion=%s",
			cheapTag, cheap.Pricing.Completion, dearTag, dear.Pricing.Completion)
	}
	cheapPrice := metering.Price{InputPerMTok: oraclePerMTok(cheap.Pricing.Prompt), OutputPerMTok: oraclePerMTok(cheap.Pricing.Completion)}
	dearPrice := metering.Price{InputPerMTok: oraclePerMTok(dear.Pricing.Prompt), OutputPerMTok: oraclePerMTok(dear.Pricing.Completion)}

	// Real metered seam + tenant tree. Wire the two composite prices, the bare-model fallback
	// price, and an operator credential per vendor (both reachable, so routing — not a missing
	// cred — decides the winner).
	f := metertest.New(t)
	f.Runtime.SetPrice(e2eModel, cheapPrice)
	f.Runtime.SetPrice(cheapTag+"|"+e2eModel, cheapPrice)
	f.Runtime.SetPrice(dearTag+"|"+e2eModel, dearPrice)
	f.Runtime.SetOperatorCredential(cheapTag, "sk-cheap")
	f.Runtime.SetOperatorCredential(dearTag, "sk-dear")

	const pt, ct = 1000, 500
	cheapProv := &e2eFake{vendor: cheapTag, pricing: adapterPricing(cheap), pt: pt, ct: ct}
	dearProv := &e2eFake{vendor: dearTag, pricing: adapterPricing(dear), pt: pt, ct: ct}

	c := catalog.New()
	// Register dear FIRST so registration order does not favor cheap — sort:price must reorder.
	if err := c.Register(context.Background(), dearProv); err != nil {
		t.Fatalf("register dear: %v", err)
	}
	if err := c.Register(context.Background(), cheapProv); err != nil {
		t.Fatalf("register cheap: %v", err)
	}

	h := core.NewHandler(core.Config{
		Meter:   f.Meter,
		Catalog: c,
		Now:     func() time.Time { return time.Unix(1700000000, 0) },
		NewID:   func() string { return "chatcmpl-e2e" },
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	body := `{"model":"` + e2eModel + `","messages":[{"role":"user","content":"hello routed world"}],"provider":{"sort":"price"}}`
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST chat: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var out struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Usage struct {
			Cost   float64 `json:"cost"`
			IsBYOK bool    `json:"is_byok"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode chat response: %v", err)
	}

	// The CHEAPER vendor served; the dearer fake was never reached.
	if cheapProv.calls != 1 || dearProv.calls != 0 {
		t.Fatalf("calls: cheap(%s)=%d dear(%s)=%d, want 1/0 (sort:price picks cheapest)", cheapTag, cheapProv.calls, dearTag, dearProv.calls)
	}
	// usage.cost is the cheaper endpoint's settled price — the oracle-derived truth.
	wantCost := cheapPrice.CostUSD(pt, ct, 0, 0)
	if out.Usage.Cost != wantCost {
		t.Fatalf("usage.cost = %v, want %v (cheapest captured endpoint's price, not the dearer)", out.Usage.Cost, wantCost)
	}
	if out.Usage.Cost == dearPrice.CostUSD(pt, ct, 0, 0) {
		t.Fatalf("usage.cost equals the DEARER endpoint's price — wrong endpoint settled")
	}
	if out.ID == "" {
		t.Fatal("response carried no completion/generation id to read usage back with")
	}

	// Provider attribution via the /generation read (outcome-F dependency: no response.provider
	// field on main yet). provider_name must be the cheaper vendor; total_cost must match.
	gen := getGeneration(t, srv.URL, out.ID, metertest.DevKey)
	if gen.Data.ProviderName == nil || *gen.Data.ProviderName != cheapTag {
		t.Fatalf("/generation.provider_name = %v, want %q (the served — cheapest — captured vendor)", gen.Data.ProviderName, cheapTag)
	}
	if gen.Data.TotalCost != wantCost {
		t.Fatalf("/generation.total_cost = %v, want %v (cheapest endpoint settle)", gen.Data.TotalCost, wantCost)
	}
	if gen.Data.Model != e2eModel {
		t.Fatalf("/generation.model = %q, want %q", gen.Data.Model, e2eModel)
	}
	t.Logf("e2e sort:price over captured %s → served %q @ cost %.8f (dearer %q @ %.8f avoided)",
		e2eModel, cheapTag, wantCost, dearTag, dearPrice.CostUSD(pt, ct, 0, 0))
}

// adapterPricing shape-translates a captured oracle endpoint's pricing (USD/token strings) into
// freerouter's adapter.Pricing verbatim — the same string units, no conversion.
func adapterPricing(e parity.OracleEndpoint) adapter.Pricing {
	return adapter.Pricing{Prompt: e.Pricing.Prompt, Completion: e.Pricing.Completion, Request: e.Pricing.Request, Image: e.Pricing.Image}
}

// endpointByTag returns the captured endpoint with the given tag (fails the caller's derivation
// if absent by returning a zero value — callers pass tags that came from the same fixture).
func endpointByTag(fx *parity.EndpointsFixture, tag string) parity.OracleEndpoint {
	for _, e := range fx.Endpoints {
		if e.Tag == tag {
			return e
		}
	}
	return parity.OracleEndpoint{}
}

// getGeneration GETs /api/v1/generation?id= as the tenant and decodes the oracle envelope.
func getGeneration(t *testing.T, base, id, bearer string) core.GenerationResponse {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, base+"/api/v1/generation?id="+id, nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /generation: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /generation status = %d, want 200", resp.StatusCode)
	}
	var g core.GenerationResponse
	if err := json.NewDecoder(resp.Body).Decode(&g); err != nil {
		t.Fatalf("decode /generation: %v", err)
	}
	return g
}
