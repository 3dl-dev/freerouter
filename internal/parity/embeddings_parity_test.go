package parity_test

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

// embeddings_parity_test.go proves ORACLE-DERIVED conformance for POST /embeddings: a real
// metered embeddings round-trip through freerouter's gateway (reserve→egress→settle against a
// fake embeddings upstream) whose emitted request + response shapes conform, field-by-field, to
// the schemas DERIVED from the captured OpenRouter OpenAPI /embeddings request/response (no
// hand-written expected values). The oracle DOES declare /embeddings, so these are Class-A
// oracle-derived assertions (unlike legacy /completions — see text_completions_parity_test.go).

const embParityModel = "BAAI/bge-parity"
const embParityVendor = "fakeembedparity"

// embParityProvider is an adapter.Provider that also implements adapter.EmbeddingsProvider,
// returning a fixed oracle-shaped embeddings response.
type embParityProvider struct{}

func (embParityProvider) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:         embParityVendor,
		DisplayName:  embParityVendor,
		Auth:         adapter.Auth{Scheme: "bearer"},
		OpenAICompat: adapter.OpenAICompat{ChatCompletionsPath: "/v1/chat/completions", Streaming: "sse"},
	}
}

func (embParityProvider) Models(context.Context) ([]adapter.Model, error) {
	return []adapter.Model{{
		ID:            embParityModel,
		CanonicalSlug: embParityModel,
		Name:          embParityModel,
		ContextLength: 512,
		Pricing:       adapter.Pricing{Prompt: "0.00000001"},
	}}, nil
}

func (embParityProvider) Chat(context.Context, adapter.ChatRequest) (adapter.ChatResponse, error) {
	return adapter.ChatResponse{}, adapter.NewProviderError(embParityVendor, http.StatusBadRequest, nil)
}

func (embParityProvider) ChatStream(context.Context, adapter.ChatRequest, func(adapter.ChatChunk) error) error {
	return adapter.NewProviderError(embParityVendor, http.StatusBadRequest, nil)
}

func (embParityProvider) Embeddings(context.Context, adapter.EmbeddingsRequest) (adapter.EmbeddingsResponse, error) {
	return adapter.EmbeddingsResponse{
		Object: "list",
		Model:  embParityModel,
		Data: []adapter.Embedding{{
			Object:    "embedding",
			Index:     0,
			Embedding: json.RawMessage(`[0.0023064255,-0.009327292,0.015797347]`),
		}},
		Usage: &adapter.Usage{PromptTokens: 8, TotalTokens: 8},
	}, nil
}

func embParityServer(t *testing.T) *httptest.Server {
	t.Helper()
	f := metertest.New(t)
	price := metering.Price{InputPerMTok: 10.0}
	f.Runtime.SetPrice(embParityModel, price)
	f.Runtime.SetPrice(embParityVendor+"|"+embParityModel, price)
	f.Runtime.SetOperatorCredential(embParityVendor, "sk-embed-parity")

	cat := catalog.New()
	if err := cat.Register(context.Background(), embParityProvider{}); err != nil {
		t.Fatalf("register embeddings provider: %v", err)
	}
	h := core.NewHandler(core.Config{
		Meter:   f.Meter,
		Catalog: cat,
		Now:     func() time.Time { return time.Unix(1700000000, 0) },
		NewID:   func() string { return "embd-parity" },
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// TestEmbeddings_RequestShapeParity: the canonical embeddings REQUEST freerouter accepts conforms
// to the oracle POST /embeddings request schema (all fields oracle-known + correctly typed, the
// oracle-required fields present).
func TestEmbeddings_RequestShapeParity(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}
	reqSchema := openapi.NodeSchema(openapi.RequestSchemaNode("/embeddings", "post"))
	if len(reqSchema) == 0 {
		t.Fatal("oracle /embeddings request schema derived empty")
	}
	// The request a drop-in client sends (only oracle-declared fields).
	reqObj := map[string]any{
		"model":           embParityModel,
		"input":           "The quick brown fox jumps over the lazy dog",
		"encoding_format": "float",
	}
	r := parity.Compare("POST /embeddings request vs oracle request schema", reqObj, reqSchema)
	assertRatchet(t, r, nil)
}

// TestEmbeddings_ResponseShapeParity: a real metered embeddings round-trip's response envelope,
// its data[] item, and its usage all conform to the oracle POST /embeddings response schema.
func TestEmbeddings_ResponseShapeParity(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}
	srv := embParityServer(t)

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/embeddings",
		strings.NewReader(`{"model":"`+embParityModel+`","input":"hello parity"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /embeddings: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var obj map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&obj); err != nil {
		t.Fatalf("decode: %v", err)
	}

	respNode := openapi.ResponseSchemaNode("/embeddings", "post")
	if respNode == nil {
		t.Fatal("oracle /embeddings response schema node absent")
	}

	// Top-level envelope vs the oracle inline response schema.
	r := parity.Compare("POST /embeddings response vs oracle response schema", obj, openapi.NodeSchema(respNode))
	assertRatchet(t, r, nil)

	// data[0] vs the oracle data item schema.
	data, ok := obj["data"].([]any)
	if !ok || len(data) == 0 {
		t.Fatalf("response.data is empty: %v", obj["data"])
	}
	item, ok := data[0].(map[string]any)
	if !ok {
		t.Fatalf("data[0] is not an object: %T", data[0])
	}
	ri := parity.Compare("embeddings data[0] vs oracle embedding item schema", item, openapi.NodeSchema(openapi.ItemsNode(openapi.PropNode(respNode, "data"))))
	assertRatchet(t, ri, nil)

	// usage vs the oracle usage schema (incl. the moat cost/is_byok, which ARE oracle usage fields).
	usage, ok := obj["usage"].(map[string]any)
	if !ok {
		t.Fatalf("response.usage is not an object: %T", obj["usage"])
	}
	ru := parity.Compare("embeddings usage vs oracle usage schema", usage, openapi.NodeSchema(openapi.PropNode(respNode, "usage")))
	assertRatchet(t, ru, nil)
}
