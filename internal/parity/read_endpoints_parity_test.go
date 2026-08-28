package parity_test

// Oracle-conformance for the READ endpoints added in OpenRouter-parity epic #5:
//   - GET /models/:author/:slug/endpoints  (oracle ListEndpointsResponse / PublicEndpoint)
//   - GET /providers                       (oracle inline /providers item)
//   - GET /key                             (oracle inline /key data)
//   - GET /activity                        (oracle ActivityItem)
//   - richer GET /generation               (oracle inline /generation data)
//
// Each test drives a REAL freerouter gateway as a user and asserts the emitted shape conforms
// to the schema DERIVED from the captured oracle fixture (openapi.json + endpoints/*.json) —
// never a hand-written expectation. Documented, ratchet-tracked gaps (fields freerouter cannot
// yet source truthfully) are the accepted-missing baselines below, each pending the quant field
// (freerouter-49e) or request-context capture.
//
// EPIC #3 (endpoint telemetry) is now LANDED: TestModelEndpoints_TelemetryPopulated tightens the
// per-endpoint uptime/latency/throughput facets from shaped-null to MEASURED-and-conformant, so
// the gain is ratchet-locked (a regression to null fails that test). The `/key` usage-aggregate
// and `/generation` request-context gaps below are SEPARATE lanes, not this per-endpoint health.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/catalog/health"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/parity"
)

// multiProviderModelID matches a captured endpoints fixture so the PublicEndpoint schema can
// be ENRICHED with that model's real per-endpoint corpus (which carries null telemetry facets
// in the public capture), grounding the nullable-facet comparison in captured truth.
const multiProviderModelID = "meta-llama/llama-3.3-70b-instruct"

// TestModelEndpoints_ShapeParity registers TWO vendors serving one model id and asserts GET
// /models/:a/:s/endpoints returns both, each endpoint conforming to the oracle PublicEndpoint
// (enriched with the captured corpus) and the envelope to ListEndpointsResponse.
func TestModelEndpoints_ShapeParity(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}

	cat := catalog.New()
	ctx := context.Background()
	if err := cat.Register(ctx, endpointsTestProvider{slug: "vendor-a", display: "Vendor A", modelID: multiProviderModelID,
		pricing: adapter.Pricing{Prompt: "0.0000001", Completion: "0.00000032"}}); err != nil {
		t.Fatalf("register vendor-a: %v", err)
	}
	if err := cat.Register(ctx, endpointsTestProvider{slug: "vendor-b", display: "Vendor B", modelID: multiProviderModelID,
		pricing: adapter.Pricing{Prompt: "0.0000002", Completion: "0.0000005"}}); err != nil {
		t.Fatalf("register vendor-b: %v", err)
	}

	h := core.NewHandler(core.Config{Catalog: cat})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	var env struct {
		Data map[string]any `json:"data"`
	}
	getJSON(t, srv.URL+"/api/v1/models/"+multiProviderModelID+"/endpoints", "", &env)
	if env.Data == nil {
		t.Fatal("endpoints response carried no data envelope")
	}

	// Envelope vs oracle ListEndpointsResponse.
	r := parity.Compare("GET /models/:a/:s/endpoints envelope vs oracle `ListEndpointsResponse`",
		env.Data, openapi.ObjectSchema("ListEndpointsResponse"))
	assertRatchet(t, r, nil)

	rawEps, ok := env.Data["endpoints"].([]any)
	if !ok || len(rawEps) != 2 {
		t.Fatalf("want 2 endpoints for the multi-provider model, got %v", env.Data["endpoints"])
	}

	// Per-endpoint vs oracle PublicEndpoint, enriched with the captured per-endpoint corpus so
	// the (public-capture-null) latency/throughput facets are honored as real nullable variance.
	corpus, err := parity.LoadEndpointObjects(multiProviderModelID)
	if err != nil {
		t.Fatalf("load endpoint corpus: %v", err)
	}
	epSchema := openapi.ObjectSchema("PublicEndpoint").EnrichTypes(corpus)

	tags := map[string]bool{}
	for i, e := range rawEps {
		ep, ok := e.(map[string]any)
		if !ok {
			t.Fatalf("endpoint[%d] is not an object: %T", i, e)
		}
		re := parity.Compare("endpoints[] endpoint vs oracle `PublicEndpoint`", ep, epSchema)
		assertRatchet(t, re, nil)
		if tag, _ := ep["tag"].(string); tag != "" {
			tags[tag] = true
		}
	}
	if len(tags) != 2 {
		t.Fatalf("expected 2 DISTINCT endpoint tags (multi-provider), got %v", tags)
	}
}

// TestModelEndpoints_TelemetryPopulated is the epic #3 ratchet-TIGHTENING: the per-endpoint
// uptime/latency/throughput facets — shaped-null "pending #3" in TestModelEndpoints_ShapeParity
// — are now POPULATED from measured health and must conform to the oracle. With a telemetry
// store wired and metrics recorded for each endpoint key, GET /models/:a/:s/endpoints emits
// real uptime_last_30m (number) and latency_last_30m / throughput_last_30m (PercentileStats
// objects), NOT null. This locks the gain in: were the endpoints handler to regress to null,
// this test fails.
func TestModelEndpoints_TelemetryPopulated(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}

	cat := catalog.New()
	ctx := context.Background()
	if err := cat.Register(ctx, endpointsTestProvider{slug: "vendor-a", display: "Vendor A", modelID: multiProviderModelID,
		pricing: adapter.Pricing{Prompt: "0.0000001", Completion: "0.00000032"}}); err != nil {
		t.Fatalf("register vendor-a: %v", err)
	}
	if err := cat.Register(ctx, endpointsTestProvider{slug: "vendor-b", display: "Vendor B", modelID: multiProviderModelID,
		pricing: adapter.Pricing{Prompt: "0.0000002", Completion: "0.0000005"}}); err != nil {
		t.Fatalf("register vendor-b: %v", err)
	}

	// Record measured health for each endpoint key (vendor|modelID): a mix of successes so
	// uptime, latency percentiles, and throughput percentiles all populate.
	store := health.NewStore()
	for _, vendor := range []string{"vendor-a", "vendor-b"} {
		key := vendor + "|" + multiProviderModelID
		store.Record(key, health.Outcome{Success: true, Latency: 20 * time.Millisecond, OutputTokens: 200, Duration: time.Second})
		store.Record(key, health.Outcome{Success: true, Latency: 40 * time.Millisecond, OutputTokens: 400, Duration: time.Second})
		store.Record(key, health.Outcome{Success: true, Latency: 30 * time.Millisecond, OutputTokens: 300, Duration: time.Second})
	}

	h := core.NewHandler(core.Config{Catalog: cat, Health: store})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	var env struct {
		Data map[string]any `json:"data"`
	}
	getJSON(t, srv.URL+"/api/v1/models/"+multiProviderModelID+"/endpoints", "", &env)
	rawEps, ok := env.Data["endpoints"].([]any)
	if !ok || len(rawEps) != 2 {
		t.Fatalf("want 2 endpoints, got %v", env.Data["endpoints"])
	}

	epSchema := openapi.ObjectSchema("PublicEndpoint")
	psSchema := openapi.ObjectSchema("PercentileStats")
	for i, e := range rawEps {
		ep, ok := e.(map[string]any)
		if !ok {
			t.Fatalf("endpoint[%d] not an object: %T", i, e)
		}
		// Still oracle-conformant as a whole (no divergent names/types) with telemetry populated.
		re := parity.Compare("populated endpoint vs oracle `PublicEndpoint`", ep, epSchema)
		assertRatchet(t, re, nil)

		// The three telemetry facets are now REAL, not null.
		up, ok := ep["uptime_last_30m"].(float64)
		if !ok || up != 100 {
			t.Fatalf("endpoint[%d] uptime_last_30m = %v, want 100 (measured, not null)", i, ep["uptime_last_30m"])
		}
		lat, ok := ep["latency_last_30m"].(map[string]any)
		if !ok {
			t.Fatalf("endpoint[%d] latency_last_30m = %v, want a PercentileStats object (not null)", i, ep["latency_last_30m"])
		}
		if r := parity.Compare("latency_last_30m vs oracle `PercentileStats`", lat, psSchema); !r.DropInParseable() {
			t.Fatalf("endpoint[%d] latency percentileStats diverges: %s", i, r.String())
		}
		tp, ok := ep["throughput_last_30m"].(map[string]any)
		if !ok {
			t.Fatalf("endpoint[%d] throughput_last_30m = %v, want a PercentileStats object (not null)", i, ep["throughput_last_30m"])
		}
		if r := parity.Compare("throughput_last_30m vs oracle `PercentileStats`", tp, psSchema); !r.DropInParseable() {
			t.Fatalf("endpoint[%d] throughput percentileStats diverges: %s", i, r.String())
		}
		// p50 latency is the measured median (30ms across 20/30/40).
		if p50, _ := lat["p50"].(float64); p50 != 30 {
			t.Fatalf("endpoint[%d] latency p50 = %v, want 30 (median measured)", i, p50)
		}
	}
}

// TestProviders_ShapeParity asserts GET /providers returns the distinct vendor directory,
// each item conforming to the oracle /providers item schema (derived from the inline path
// response — no named component).
func TestProviders_ShapeParity(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}

	cat := catalog.New()
	ctx := context.Background()
	if err := cat.Register(ctx, endpointsTestProvider{slug: "vendor-a", display: "Vendor A", modelID: "a/model-1", tos: "https://vendor-a.test/tos"}); err != nil {
		t.Fatalf("register vendor-a: %v", err)
	}
	if err := cat.Register(ctx, endpointsTestProvider{slug: "vendor-b", display: "Vendor B", modelID: "b/model-1"}); err != nil {
		t.Fatalf("register vendor-b: %v", err)
	}

	h := core.NewHandler(core.Config{Catalog: cat})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	var env struct {
		Data []map[string]any `json:"data"`
	}
	getJSON(t, srv.URL+"/api/v1/providers", "", &env)
	if len(env.Data) != 2 {
		t.Fatalf("want 2 distinct providers, got %d", len(env.Data))
	}

	// Oracle schema derived from the INLINE /providers response: data → items → object schema.
	node := openapi.ResponseSchemaNode("/providers", "get")
	itemSchema := openapi.NodeSchema(openapi.ItemsNode(openapi.PropNode(node, "data")))
	if len(itemSchema) == 0 {
		t.Fatal("could not derive oracle /providers item schema from the fixture")
	}
	for i, p := range env.Data {
		r := parity.Compare("GET /providers item vs oracle /providers schema", p, itemSchema)
		assertRatchet(t, r, nil)
		if p["name"] == "" || p["slug"] == "" {
			t.Fatalf("provider[%d] missing name/slug: %v", i, p)
		}
	}
}

// acceptedKeyMissing tracks the oracle-REQUIRED /key fields freerouter does not yet surface:
// the lifetime + period usage aggregates. The meter seam exposes the tenant's spendable
// BALANCE (emitted as limit_remaining), not a lifetime usage roll-up, which is explicitly not
// fabricated (CONTRACT-USAGE-3) — it awaits usage telemetry (epic #3). Sorted.
var acceptedKeyMissing = []string{
	"byok_usage", "byok_usage_daily", "byok_usage_monthly", "byok_usage_weekly",
	"usage", "usage_daily", "usage_monthly", "usage_weekly",
}

// TestKey_ShapeParity drives GET /key as the tenant and asserts the emitted key info conforms
// to the oracle inline /key `data` schema, with the deferred usage aggregates ratchet-tracked.
func TestKey_ShapeParity(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}
	f := metertest.New(t)
	h := core.NewHandler(core.Config{Meter: f.Meter})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	var env struct {
		Data map[string]any `json:"data"`
	}
	getJSON(t, srv.URL+"/api/v1/key", metertest.DevKey, &env)
	if env.Data == nil {
		t.Fatal("/key response carried no data envelope")
	}

	dataSchema := openapi.NodeSchema(openapi.PropNode(openapi.ResponseSchemaNode("/key", "get"), "data"))
	if len(dataSchema) == 0 {
		t.Fatal("could not derive oracle /key data schema from the fixture")
	}
	r := parity.Compare("GET /key data vs oracle /key schema", env.Data, dataSchema)
	assertRatchet(t, r, acceptedKeyMissing)

	// The spendable balance really surfaced (limit_remaining), not fabricated.
	if _, ok := env.Data["limit_remaining"].(float64); !ok {
		t.Fatalf("/key limit_remaining not a number: %v", env.Data["limit_remaining"])
	}
}

// TestActivity_ShapeParity records one metered chat then asserts GET /activity returns a
// grouped rollup conforming to the oracle ActivityItem.
func TestActivity_ShapeParity(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}
	f := metertest.New(t)
	f.RunMeteredChat(t, metertest.DevKey, core.ChatCompletionRequest{
		Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("hello activity")}},
	})

	h := core.NewHandler(core.Config{Meter: f.Meter})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	var env struct {
		Data []map[string]any `json:"data"`
	}
	getJSON(t, srv.URL+"/api/v1/activity", metertest.DevKey, &env)
	if len(env.Data) == 0 {
		t.Fatal("/activity returned no grouped rows after a recorded chat")
	}

	itemSchema := openapi.ObjectSchema("ActivityItem")
	for _, it := range env.Data {
		r := parity.Compare("GET /activity item vs oracle `ActivityItem`", it, itemSchema)
		assertRatchet(t, r, nil)
	}
}

// acceptedGenerationMissing tracks the oracle-REQUIRED /generation `data` fields freerouter
// cannot source truthfully: the two NON-nullable request-provenance strings (`origin`,
// `data_region`) not captured on the metered read path. Every OTHER unmeasured field is
// oracle-NULLABLE and emitted as JSON null instead (shaped, not omitted), so only these two
// remain — pending request-context capture (epic #3). Sorted.
var acceptedGenerationMissing = []string{"data_region", "origin"}

// TestGeneration_RicherShapeParity records one metered chat then asserts the richer GET
// /generation response conforms to the oracle inline /generation `data` schema, with the two
// unsourced non-nullable strings ratchet-tracked and every other unmeasured field shaped-null.
func TestGeneration_RicherShapeParity(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}
	f := metertest.New(t)
	res := f.RunMeteredChat(t, metertest.DevKey, core.ChatCompletionRequest{
		Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("hello generation")}},
	})
	genID := res.Settled.GenerationID
	if genID == "" {
		t.Fatal("metered chat produced no generation id")
	}

	h := core.NewHandler(core.Config{Meter: f.Meter})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	var env struct {
		Data map[string]any `json:"data"`
	}
	getJSON(t, srv.URL+"/api/v1/generation?id="+genID, metertest.DevKey, &env)
	if env.Data == nil {
		t.Fatal("/generation response carried no data envelope")
	}

	dataSchema := openapi.NodeSchema(openapi.PropNode(openapi.ResponseSchemaNode("/generation", "get"), "data"))
	if len(dataSchema) == 0 {
		t.Fatal("could not derive oracle /generation data schema from the fixture")
	}
	r := parity.Compare("GET /generation data vs oracle /generation schema", env.Data, dataSchema)
	assertRatchet(t, r, acceptedGenerationMissing)
}

// ── helpers ──────────────────────────────────────────────────────────────────────────

// getJSON performs a GET (optionally tenant-authenticated) and decodes the JSON body into v.
func getJSON(t *testing.T, url, bearer string, v any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("build GET %s: %v", url, err)
	}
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

// endpointsTestProvider is a minimal adapter.Provider used to build multi-provider catalogs
// for the read-endpoint parity tests. Its Chat/ChatStream are never exercised (these are read
// surfaces), so they are inert.
type endpointsTestProvider struct {
	slug    string
	display string
	modelID string
	pricing adapter.Pricing
	tos     string
}

func (p endpointsTestProvider) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:         p.slug,
		DisplayName:  p.display,
		BaseURL:      "https://api." + p.slug + ".test",
		Auth:         adapter.Auth{Scheme: "bearer"},
		OpenAICompat: adapter.OpenAICompat{ChatCompletionsPath: "/v1/chat/completions", Streaming: "sse"},
		DataPolicy:   adapter.DataPolicy{Retention: "zero", TosURL: p.tos},
	}
}

func (p endpointsTestProvider) Models(context.Context) ([]adapter.Model, error) {
	instruct := "chatml"
	return []adapter.Model{{
		ID:            p.modelID,
		Name:          "Llama 3.3 70B Instruct",
		Created:       1692901234,
		Description:   "A multi-provider model exercising the endpoints read surface.",
		ContextLength: 131072,
		Architecture: adapter.Architecture{
			Modality:         "text->text",
			InputModalities:  []string{"text"},
			OutputModalities: []string{"text"},
			Tokenizer:        "Llama3",
			InstructType:     &instruct,
		},
		Pricing:             p.pricing,
		TopProvider:         adapter.TopProvider{ContextLength: 131072, MaxCompletionTokens: 16384, IsModerated: false},
		SupportedParameters: []string{"temperature", "top_p", "max_tokens"},
	}}, nil
}

func (p endpointsTestProvider) Chat(context.Context, adapter.ChatRequest) (adapter.ChatResponse, error) {
	return adapter.ChatResponse{}, nil
}

func (p endpointsTestProvider) ChatStream(context.Context, adapter.ChatRequest, func(adapter.ChatChunk) error) error {
	return nil
}

var _ adapter.Provider = endpointsTestProvider{}
