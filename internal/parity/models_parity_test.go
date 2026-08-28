package parity_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/parity"
)

// acceptedModelMissing is the DOCUMENTED, tracked set of oracle-REQUIRED model fields
// freerouter's model object cannot yet emit. It is now EMPTY: parity epic #5 closed the last
// three /models gaps, shaped to the oracle —
//   - links              : {"details":"/api/v1/models/{id}/endpoints"} — derived by the
//     /models handler now that the per-model endpoints read route exists (epic #5).
//   - default_parameters : nullable object; emitted null until real per-model defaults land.
//   - supported_voices   : array|null; emitted null (non-TTS) until audio metadata lands.
//
// The ratchet keeps this at zero: dropping any required field, or (for the two nullable ones)
// a future non-null population that regresses, fails the run.
//
// NOTE (informational, not a ratchet failure): the oracle's OpenAPI does NOT mark
// description / expiration_date / knowledge_cutoff / hugging_face_id as required, so
// freerouter omitting expiration_date & knowledge_cutoff is oracle-legal (optional). The
// live catalog happens to populate them on every current model; a breadth lane may add
// them for closer fidelity, but they are not a required-field violation.
var acceptedModelMissing = []string{}

// TestModels_ObjectShapeParity is the FIRST capturable-surface proof of the harness. It
// stands up a real freerouter gateway, registers a provider, calls GET /api/v1/models, and
// asserts each field freerouter emits conforms to the ORACLE model-object schema derived
// from the captured fixtures (OpenAPI `Model`, enriched with the live models.json corpus).
//
// The registered model is deliberately FULLY POPULATED (every adapter.Model field set to a
// non-empty value) so `omitempty` cannot hide a field the TYPE can carry — isolating the
// STRUCTURAL parity of freerouter's model type from any one adapter's sparseness. This is
// not hand-writing oracle values: the comparison target is entirely fixture-derived; the
// populated instance only exercises freerouter's own schema to its fullest.
func TestModels_ObjectShapeParity(t *testing.T) {
	// ── Oracle schema, derived from the captured fixtures (the truth). ──
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}
	live, err := parity.LoadModels()
	if err != nil {
		t.Fatalf("load oracle models: %v", err)
	}

	modelSchema := openapi.ObjectSchema("Model").EnrichTypes(live.Data)
	if modelSchema == nil {
		t.Fatal("oracle has no `Model` component schema")
	}

	// ── Drive freerouter as a user: its real /models over HTTP. ──
	emitted := freerouterModelObject(t)

	// ── Compare + ratchet the top-level model object. ──
	r := parity.Compare("GET /models model object vs oracle OpenAPI `Model`", emitted, modelSchema)
	assertRatchet(t, r, acceptedModelMissing)

	// ── Nested objects: prove names/types/nesting match, not just the top level. ──
	// architecture, pricing, top_provider each compared against their own oracle component
	// (resolved from the Model property $ref), enriched with the live nested corpus.
	assertNested(t, openapi, "architecture", emitted, live.Data)
	assertNested(t, openapi, "pricing", emitted, live.Data)
	assertNested(t, openapi, "top_provider", emitted, live.Data)
}

// assertNested compares a nested object freerouter emitted (e.g. model.architecture)
// against the oracle component that Model's property $ref points at. Nested oracle
// components carry their OWN required[]; freerouter conforms on all of these today, so no
// baseline is needed (a regression would fail the run).
func assertNested(t *testing.T, o *parity.OpenAPI, field string, model map[string]any, live []map[string]any) {
	t.Helper()
	comp := o.RefComponent("Model", field)
	if comp == "" {
		t.Fatalf("oracle Model has no $ref component for nested field %q", field)
	}
	nestedSchema := o.ObjectSchema(comp).EnrichTypes(collectNestedField(live, field))
	nestedObj, ok := model[field].(map[string]any)
	if !ok {
		t.Fatalf("freerouter model.%s is not an object: %T", field, model[field])
	}
	r := parity.Compare("GET /models model."+field+" vs oracle `"+comp+"`", nestedObj, nestedSchema)
	assertRatchet(t, r, nil) // no accepted gaps for nested components
}

// collectNestedField mirrors parity.collectNested for the _test package (which cannot see
// the unexported helper): pull field's object value from each live model.
func collectNestedField(live []map[string]any, field string) []map[string]any {
	var out []map[string]any
	for _, m := range live {
		if v, ok := m[field].(map[string]any); ok {
			out = append(out, v)
		}
	}
	return out
}

// freerouterModelObject boots a real core gateway with a catalog containing one fully-
// populated model, calls GET /api/v1/models over HTTP, and returns the first model object
// exactly as freerouter serialized it on the wire (decoded generically so the RAW shape is
// what gets compared).
func freerouterModelObject(t *testing.T) map[string]any {
	t.Helper()
	cat := catalog.New()
	if err := cat.Register(context.Background(), fullyPopulatedProvider{}); err != nil {
		t.Fatalf("register parity provider: %v", err)
	}
	h := core.NewHandler(core.Config{Catalog: cat})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/api/v1/models")
	if err != nil {
		t.Fatalf("GET /api/v1/models: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/models status = %d, want 200", resp.StatusCode)
	}
	var env struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode /models: %v", err)
	}
	if len(env.Data) != 1 {
		t.Fatalf("freerouter /models returned %d models, want 1", len(env.Data))
	}
	return env.Data[0]
}

// fullyPopulatedProvider is a minimal adapter.Provider whose single model populates EVERY
// adapter.Model field with a non-empty value, so the parity test measures freerouter's
// model-type structural parity (not omitempty sparseness). It is test-only.
type fullyPopulatedProvider struct{}

func (fullyPopulatedProvider) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:         "parity",
		DisplayName:  "Parity Fixture Provider",
		BaseURL:      "https://api.vendor.com",
		Auth:         adapter.Auth{Scheme: "bearer"},
		OpenAICompat: adapter.OpenAICompat{ChatCompletionsPath: "/v1/chat/completions", Streaming: "sse"},
	}
}

func (fullyPopulatedProvider) Models(context.Context) ([]adapter.Model, error) {
	hf := "parity/model-1"
	instruct := "chatml"
	return []adapter.Model{{
		ID:            "parity/model-1",
		CanonicalSlug: "parity/model-1-20260101",
		HuggingFaceID: &hf,
		Name:          "Parity Model 1",
		Created:       1700000000,
		Description:   "Fully-populated model exercising every adapter.Model field for shape parity.",
		ContextLength: 128000,
		Architecture: adapter.Architecture{
			Modality:         "text->text",
			InputModalities:  []string{"text"},
			OutputModalities: []string{"text"},
			Tokenizer:        "GPT",
			InstructType:     &instruct,
		},
		Pricing: adapter.Pricing{
			Prompt:            "0.000003",
			Completion:        "0.000015",
			Request:           "0",
			Image:             "0",
			WebSearch:         "0",
			InputCacheRead:    "0",
			InputCacheWrite:   "0",
			InternalReasoning: "0",
		},
		TopProvider:         adapter.TopProvider{ContextLength: 128000, MaxCompletionTokens: 16384, IsModerated: true},
		PerRequestLimits:    nil, // emits JSON null — matches the oracle (always null in live data)
		SupportedParameters: []string{"temperature", "top_p", "max_tokens", "stop", "seed"},
	}}, nil
}

func (fullyPopulatedProvider) Chat(context.Context, adapter.ChatRequest) (adapter.ChatResponse, error) {
	return adapter.ChatResponse{}, nil
}

func (fullyPopulatedProvider) ChatStream(context.Context, adapter.ChatRequest, func(adapter.ChatChunk) error) error {
	return nil
}

var _ adapter.Provider = fullyPopulatedProvider{}
