package core_test

// variants_auto_test.go proves routing-engine outcome E END-TO-END through the REAL metered path
// (fake providers over the linked metering seam, nothing mocked at the meter boundary): the
// :nitro/:floor/:free variants desugar and reorder/filter a MULTI-ENDPOINT fixture so the endpoint
// that actually serves matches the variant's intent; the minimal openrouter/auto heuristic picks a
// catalog model and the response echoes the REAL served model (never "openrouter/auto"); and the
// legacy route:"fallback" alias enables fallback. Assertions read the served endpoint off the
// served-provider indicator freerouter_metadata (outcome F) and the linked ledger — the same surfaces a real client
// and /generation use. Variant desugaring + models[] fallback themselves are already implemented
// (resolve.go / routing.go); this lane adds auto + route:fallback and proves the whole set e2e.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// pricing renders per-MTok rates as the per-token decimal strings an adapter declares (what the
// resolver sorts/filters on).
func pricing(promptPerMTok, complPerMTok float64) adapter.Pricing {
	return adapter.Pricing{
		Prompt:     perTokenStr(promptPerMTok),
		Completion: perTokenStr(complPerMTok),
	}
}

func perTokenStr(perMTok float64) string {
	// 'f' with -1 precision renders the per-token value in plain decimal (no scientific notation,
	// which the catalog's ParseFloat would still accept but which reads poorly in fixtures).
	return strconv.FormatFloat(perMTok/1_000_000, 'f', -1, 64)
}

// vEndpoint is one endpoint in a variant fixture: a vendor serving modelID at a list price, with
// the meter primed (composite + bare price) and an operator credential.
type vEndpoint struct {
	vendor  string
	modelID string
	promptM float64
	complM  float64
}

// setupVariants registers each vEndpoint as a fake provider (in order), primes the linked meter's
// prices + operator credentials, and returns the wired handler's server. Registration order is
// preserved, so a caller can make it DIFFER from price order to distinguish sort strategies.
func setupVariants(t *testing.T, f *metertest.Fixture, eps ...vEndpoint) (*httptest.Server, map[string]*fakeProvider) {
	t.Helper()
	cat := catalog.New()
	provs := make(map[string]*fakeProvider, len(eps))
	for _, e := range eps {
		p := &fakeProvider{
			vendor:   e.vendor,
			modelID:  e.modelID,
			price:    pricing(e.promptM, e.complM),
			chatResp: goodResp(fbPromptTok, fbComplTok),
		}
		if err := cat.Register(context.Background(), p); err != nil {
			t.Fatalf("register %s: %v", e.vendor, err)
		}
		provs[e.vendor] = p
		mp := metering.Price{InputPerMTok: e.promptM, OutputPerMTok: e.complM}
		f.Runtime.SetPrice(e.vendor+"|"+e.modelID, mp)
		f.Runtime.SetPrice(e.modelID, mp) // bare-id fallback (estimate / single-endpoint)
		f.Runtime.SetOperatorCredential(e.vendor, "sk-"+e.vendor)
	}
	h := core.NewHandler(core.Config{
		Meter:   f.Meter,
		Catalog: cat,
		Now:     func() time.Time { return time.Unix(1700000000, 0) },
		NewID:   func() string { return "chatcmpl-test" },
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, provs
}

// postModel POSTs a minimal non-stream chat for the given model id (variant suffix included).
func postModel(t *testing.T, srv *httptest.Server, model string) *http.Response {
	t.Helper()
	body := `{"model":"` + model + `","messages":[{"role":"user","content":"hello nested metered world"}]}`
	return fbPost(t, srv, body)
}

// decodeChat pulls the served model, usage.cost, and served-provider metadata off a response.
func decodeChat(t *testing.T, resp *http.Response) (model string, cost float64, meta *core.FreeRouterMetadata) {
	t.Helper()
	var out struct {
		Model string `json:"model"`
		Usage struct {
			Cost float64 `json:"cost"`
		} `json:"usage"`
		FreeRouterMetadata *core.FreeRouterMetadata `json:"freerouter_metadata"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode chat response: %v", err)
	}
	return out.Model, out.Usage.Cost, out.FreeRouterMetadata
}

const varModel = "acme/vary"

// ── :floor — cheapest endpoint serves ───────────────────────────────────────────────────────

// TestVariant_Floor_ServesCheapest: registration order is DEAR then CHEAP, so :floor (Sort=price)
// must REORDER — the cheap endpoint serves, and settles at the cheap price. Proves :floor's intent
// end-to-end, not just a passthrough of registration order.
func TestVariant_Floor_ServesCheapest(t *testing.T) {
	f := metertest.New(t)
	srv, provs := setupVariants(t, f,
		vEndpoint{"dear", varModel, 10, 20}, // registered first, but pricey
		vEndpoint{"cheap", varModel, 1, 2},  // cheapest
	)
	start := f.TerminusBalanceMicro(t)

	resp := postModel(t, srv, varModel+":floor")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	model, cost, meta := decodeChat(t, resp)
	if got := selectedProvider(t, meta); got != "cheap" {
		t.Fatalf(":floor served %q, want cheap (Sort=price picks the cheapest endpoint)", got)
	}
	if model != varModel {
		t.Fatalf("served model = %q, want %q", model, varModel)
	}
	wantCost := metering.Price{InputPerMTok: 1, OutputPerMTok: 2}.CostUSD(fbPromptTok, fbComplTok, 0, 0)
	if cost != wantCost {
		t.Fatalf(":floor usage.cost = %v, want %v (cheap endpoint's price)", cost, wantCost)
	}
	if provs["cheap"].callCount() != 1 || provs["dear"].callCount() != 0 {
		t.Fatalf("calls cheap=%d dear=%d, want 1/0", provs["cheap"].callCount(), provs["dear"].callCount())
	}
	ev := f.Runtime.RecordedEvents()
	if len(ev) != 1 || ev[0].Provider != "cheap" || ev[0].CostUSD != wantCost {
		t.Fatalf("settled = %+v, want one event vendor=cheap cost=%v", ev, wantCost)
	}
	if got := start - f.TerminusBalanceMicro(t); got != int64(wantCost*1_000_000) {
		t.Fatalf("wallet delta = %d, want %d (one settle at cheap price)", got, int64(wantCost*1_000_000))
	}
}

// ── :nitro — throughput sort; with no health telemetry it degrades to registration order ─────

// TestVariant_Nitro_ThroughputOrder: :nitro desugars to Sort=throughput. Health telemetry is not
// populated until epic #3, so throughput sort degrades to STABLE registration order — the FIRST-
// registered endpoint serves. With DEAR registered first, :nitro serves dear where :floor served
// cheap: the same fixture routes DIFFERENTLY per variant, proving :nitro desugared to throughput
// (not price). Metering still settles exactly once against the served endpoint.
func TestVariant_Nitro_ThroughputOrder(t *testing.T) {
	f := metertest.New(t)
	srv, provs := setupVariants(t, f,
		vEndpoint{"dear", varModel, 10, 20}, // registered first → serves under :nitro
		vEndpoint{"cheap", varModel, 1, 2},
	)
	resp := postModel(t, srv, varModel+":nitro")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	_, cost, meta := decodeChat(t, resp)
	if got := selectedProvider(t, meta); got != "dear" {
		t.Fatalf(":nitro served %q, want dear (throughput sort → registration order while health is unpopulated)", got)
	}
	wantCost := metering.Price{InputPerMTok: 10, OutputPerMTok: 20}.CostUSD(fbPromptTok, fbComplTok, 0, 0)
	if cost != wantCost {
		t.Fatalf(":nitro usage.cost = %v, want %v (served dear's price)", cost, wantCost)
	}
	if provs["dear"].callCount() != 1 || provs["cheap"].callCount() != 0 {
		t.Fatalf("calls dear=%d cheap=%d, want 1/0", provs["dear"].callCount(), provs["cheap"].callCount())
	}
	ev := f.Runtime.RecordedEvents()
	if len(ev) != 1 || ev[0].Provider != "dear" {
		t.Fatalf("settled = %+v, want one event vendor=dear", ev)
	}
}

// ── :free — filter to zero-price endpoints ──────────────────────────────────────────────────

// TestVariant_Free_ServesOnlyZeroPrice: a PAID endpoint (registered first) and a FREE endpoint
// (price 0) serve the same id. :free filters to zero-price endpoints, so only the free endpoint is
// a candidate — it serves, the paid one is never egressed, and the settle is zero cost.
func TestVariant_Free_ServesOnlyZeroPrice(t *testing.T) {
	f := metertest.New(t)
	srv, provs := setupVariants(t, f,
		vEndpoint{"paid", varModel, 3, 5}, // registered first, but filtered OUT by :free
		vEndpoint{"free", varModel, 0, 0}, // zero-price → the only :free candidate
	)
	start := f.TerminusBalanceMicro(t)

	resp := postModel(t, srv, varModel+":free")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	_, cost, meta := decodeChat(t, resp)
	if got := selectedProvider(t, meta); got != "free" {
		t.Fatalf(":free served %q, want free (zero-price filter)", got)
	}
	if meta.Endpoints.Total != 1 {
		t.Fatalf(":free candidates = %d, want 1 (paid endpoint filtered out)", meta.Endpoints.Total)
	}
	if cost != 0 {
		t.Fatalf(":free usage.cost = %v, want 0", cost)
	}
	if provs["free"].callCount() != 1 || provs["paid"].callCount() != 0 {
		t.Fatalf("calls free=%d paid=%d, want 1/0 (paid never egressed)", provs["free"].callCount(), provs["paid"].callCount())
	}
	if end := f.TerminusBalanceMicro(t); end != start {
		t.Fatalf("wallet moved by %d, want 0 (free endpoint settles zero cost)", start-end)
	}
}

// ── openrouter/auto — heuristic picks a catalog model; response echoes the SERVED model ───────

// TestAuto_PicksCheapestAndEchoesServedModel: with two DISTINCT models in the catalog (a cheap and
// a dear one), an openrouter/auto request routes to the cheap model's endpoint and the response
// Model echoes the REAL served id — never "openrouter/auto" — while freerouter_metadata.requested
// records that auto was asked for. Metering settles once at the served model's price.
func TestAuto_PicksCheapestAndEchoesServedModel(t *testing.T) {
	f := metertest.New(t)
	const cheapModel, dearModel = "vendorA/cheap", "vendorB/dear"
	srv, provs := setupVariants(t, f,
		vEndpoint{"vendorB", dearModel, 10, 20}, // registered first, but auto ranks by price
		vEndpoint{"vendorA", cheapModel, 1, 2},  // cheapest → auto's first candidate
	)
	resp := postModel(t, srv, "openrouter/auto")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	model, cost, meta := decodeChat(t, resp)
	if model == "openrouter/auto" || model == "" {
		t.Fatalf("response model = %q, want the REAL served model id (auto must echo the served model)", model)
	}
	if model != cheapModel {
		t.Fatalf("auto served model = %q, want %q (cheapest)", model, cheapModel)
	}
	if got := selectedProvider(t, meta); got != "vendorA" {
		t.Fatalf("auto served provider = %q, want vendorA", got)
	}
	if meta.Requested != "openrouter/auto" {
		t.Fatalf("metadata requested = %q, want openrouter/auto (what the client asked for)", meta.Requested)
	}
	wantCost := metering.Price{InputPerMTok: 1, OutputPerMTok: 2}.CostUSD(fbPromptTok, fbComplTok, 0, 0)
	if cost != wantCost {
		t.Fatalf("auto usage.cost = %v, want %v (served cheap model)", cost, wantCost)
	}
	if provs["vendorA"].callCount() != 1 {
		t.Fatalf("cheap model calls = %d, want 1", provs["vendorA"].callCount())
	}
	ev := f.Runtime.RecordedEvents()
	if len(ev) != 1 || ev[0].Provider != "vendorA" {
		t.Fatalf("settled = %+v, want one event vendor=vendorA", ev)
	}
}

// TestAuto_UsageInformedRanksPopularOverCheaper: end-to-end proof that auto is USAGE-INFORMED,
// not price-only (freerouter-87a). Two distinct models — a CHEAP one and a DEAR one — are in the
// catalog. First we drive real metered chats to the DEAR model so it accumulates recent usage
// volume (recorded through the seam under the same tenant). THEN an openrouter/auto request must
// pick the DEAR (popular) model over the cheaper one — the recent-usage signal overrides price —
// serving it and echoing the real served id. Cold start (the sibling TestAuto_Picks... test, which
// seeds no usage) still picks the cheapest, so both regimes are proven.
func TestAuto_UsageInformedRanksPopularOverCheaper(t *testing.T) {
	f := metertest.New(t)
	const cheapModel, dearModel = "vendorA/cheap", "vendorB/dear"
	srv, provs := setupVariants(t, f,
		vEndpoint{"vendorA", cheapModel, 1, 2},  // cheapest — price-only auto would pick this
		vEndpoint{"vendorB", dearModel, 10, 20}, // dearest, but we make it the POPULAR one
	)

	// Prime recent usage: drive 3 real metered chats to the DEAR model (each Settles + records a
	// generation event under the dev tenant). The cheap model gets none, so its recent count is 0.
	for i := 0; i < 3; i++ {
		resp := postModel(t, srv, dearModel)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("priming request %d: status = %d, want 200", i, resp.StatusCode)
		}
		resp.Body.Close()
	}
	if provs["vendorB"].callCount() != 3 {
		t.Fatalf("priming: dear model calls = %d, want 3", provs["vendorB"].callCount())
	}

	// Now openrouter/auto must rank the POPULAR (dear) model first — usage-informed, not cheapest.
	resp := postModel(t, srv, "openrouter/auto")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("auto status = %d, want 200", resp.StatusCode)
	}
	model, cost, meta := decodeChat(t, resp)
	if model != dearModel {
		t.Fatalf("usage-informed auto served %q, want %q (popular model, NOT the cheaper %q)", model, dearModel, cheapModel)
	}
	if got := selectedProvider(t, meta); got != "vendorB" {
		t.Fatalf("usage-informed auto served provider = %q, want vendorB (the popular model's endpoint)", got)
	}
	wantCost := metering.Price{InputPerMTok: 10, OutputPerMTok: 20}.CostUSD(fbPromptTok, fbComplTok, 0, 0)
	if cost != wantCost {
		t.Fatalf("auto usage.cost = %v, want %v (served the dear/popular model)", cost, wantCost)
	}
	// The auto request settles one more event against the popular model — 3 priming + 1 auto.
	if provs["vendorB"].callCount() != 4 {
		t.Fatalf("dear model calls after auto = %d, want 4 (3 priming + 1 auto)", provs["vendorB"].callCount())
	}
	if provs["vendorA"].callCount() != 0 {
		t.Fatalf("cheap model calls = %d, want 0 (never selected — auto preferred the popular model)", provs["vendorA"].callCount())
	}
}

// TestAuto_BetaAliasRecognized: openrouter/auto-beta uses the same heuristic.
func TestAuto_BetaAliasRecognized(t *testing.T) {
	f := metertest.New(t)
	srv, _ := setupVariants(t, f, vEndpoint{"solo", "solo/model", 2, 4})
	resp := postModel(t, srv, "openrouter/auto-beta")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	model, _, _ := decodeChat(t, resp)
	if model != "solo/model" {
		t.Fatalf("auto-beta served model = %q, want solo/model", model)
	}
}

// TestAuto_EmptyCatalogDegradesCleanly: with an EMPTY catalog, auto degrades to a hardcoded default
// set; none are registered, so the request fails as a clean 404 (no endpoints) — NOT a 500/panic.
// A routing-infra hiccup must never crash the request path.
func TestAuto_EmptyCatalogDegradesCleanly(t *testing.T) {
	f := metertest.New(t)
	srv, _ := setupVariants(t, f) // no endpoints registered
	resp := postModel(t, srv, "openrouter/auto")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (auto degraded to defaults, none registered → clean no-endpoints error)", resp.StatusCode)
	}
	if n := len(f.Runtime.RecordedEvents()); n != 0 {
		t.Fatalf("recorded events = %d, want 0", n)
	}
}

// ── route:"fallback" — legacy alias forces allow_fallbacks on ────────────────────────────────

// TestRouteFallbackAlias_EnablesFallback: provider.allow_fallbacks is explicitly FALSE, so without
// the alias the primary's 429 would surface and backup would never be tried. The legacy top-level
// route:"fallback" alias ensures allow_fallbacks:true — so backup serves. Proves the alias is
// wired and actually enables the fallback chain.
func TestRouteFallbackAlias_EnablesFallback(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor,
		chatErr: adapter.NewProviderError(primaryVendor, http.StatusTooManyRequests, errors.New("rate limited"))}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	// order pins the sequence; allow_fallbacks:false would normally stop after the primary.
	withoutAlias := `{"model":"` + fbModel + `","messages":[{"role":"user","content":"hi there world"}],` +
		`"provider":{"order":["` + primaryVendor + `","` + backupVendor + `"],"allow_fallbacks":false}}`
	resp := fbPost(t, srv, withoutAlias)
	if resp.StatusCode != http.StatusBadGateway {
		resp.Body.Close()
		t.Fatalf("control (no alias, allow_fallbacks:false): status = %d, want 502 (no fallback)", resp.StatusCode)
	}
	resp.Body.Close()
	if backup.callCount() != 0 {
		t.Fatalf("control: backup calls = %d, want 0 (fallback disabled)", backup.callCount())
	}

	// Same request PLUS route:"fallback" → fallback re-enabled → backup serves.
	withAlias := `{"model":"` + fbModel + `","messages":[{"role":"user","content":"hi there world"}],` +
		`"route":"fallback",` +
		`"provider":{"order":["` + primaryVendor + `","` + backupVendor + `"],"allow_fallbacks":false}}`
	resp2 := fbPost(t, srv, withAlias)
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("with route:fallback: status = %d, want 200 (alias re-enabled fallback)", resp2.StatusCode)
	}
	_, _, meta := decodeChat(t, resp2)
	if got := selectedProvider(t, meta); got != backupVendor {
		t.Fatalf("with route:fallback served %q, want %q", got, backupVendor)
	}
	if backup.callCount() != 1 {
		t.Fatalf("with route:fallback: backup calls = %d, want 1", backup.callCount())
	}
}
