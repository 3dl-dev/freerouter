package deepinfra

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/canonical"
)

// embeddings.go adds DeepInfra's OPTIONAL adapter.EmbeddingsProvider capability: an
// OpenAI-compatible POST /embeddings round-trip against DeepInfra's /v1/openai/embeddings, plus
// a curated list of real embedding models with the operator's declared LIST PRICE. DeepInfra
// serves the BAAI/bge family through the same OpenAI-shaped surface as chat (bearer auth,
// /v1/openai prefix), so this reuses the descriptor's auth exactly like Chat.
//
// BOUNDARY (identical to every adapter): this NEVER meters. The curated prices are DISPLAY
// metadata (USD-per-token strings); the in-repo meter settles embeddings by INPUT tokens
// against them via catalog.ListPriceToMeterPrice. Never "0" while billable.

// EmbeddingsPath is DeepInfra's embeddings path beneath the /v1/openai base — the standard
// OpenAI layout, alongside /chat/completions and /models.
const EmbeddingsPath = "/embeddings"

// embeddingRate is a curated embedding model's real published list price, USD PER MILLION
// input tokens. Embeddings are priced on input only (no completion), so a single rate suffices.
type embeddingRate struct {
	id           string // canonical author-namespaced id == the vendor egress id (POSTed verbatim)
	name         string
	contextLen   int
	dims         int
	inputPerMTok float64
}

// curatedEmbeddingModels is DeepInfra's curated embedding catalog. Prices approximate
// DeepInfra's published embedding rates (https://deepinfra.com/pricing) at onboarding time:
// BGE-Base ~ $0.005/1M, BGE-Large / BGE-M3 ~ $0.010/1M input tokens. A real deployment refines
// these here (data, not code). The ONE invariant: never "0" while billable.
var curatedEmbeddingModels = []embeddingRate{
	{id: "BAAI/bge-base-en-v1.5", name: "BAAI bge-base-en v1.5", contextLen: 512, dims: 768, inputPerMTok: 0.005},
	{id: "BAAI/bge-large-en-v1.5", name: "BAAI bge-large-en v1.5", contextLen: 512, dims: 1024, inputPerMTok: 0.010},
	{id: "BAAI/bge-m3", name: "BAAI bge-m3", contextLen: 8192, dims: 1024, inputPerMTok: 0.010},
}

// embeddingModels returns the curated embedding models NORMALIZED to the oracle Model shape,
// each stamped with the operator's declared LIST PRICE (input dimension only). They are appended
// to the discovered chat catalog so the model→endpoints/price index routes + prices them.
func embeddingModels() []adapter.Model {
	out := make([]adapter.Model, 0, len(curatedEmbeddingModels))
	for _, e := range curatedEmbeddingModels {
		out = append(out, adapter.Model{
			ID:            canonical.Resolve(e.id), // shared canonical author/slug (freerouter-45f + coalescing)
			CanonicalSlug: canonical.Resolve(e.id),
			Egress:        e.id, // vendor-native wire id POSTed at /embeddings (BAAI/bge-…)
			Name:          e.name,
			ContextLength: e.contextLen,
			Architecture: adapter.Architecture{
				InputModalities:  []string{"text"},
				OutputModalities: []string{"embedding"},
				Tokenizer:        "Other",
			},
			// LIST PRICE ONLY — operator display metadata. Only the prompt (input) dimension is
			// priced; embeddings have no completion. Never "0" while billable.
			Pricing: adapter.Pricing{
				Prompt:     perMTokToPerTokenString(e.inputPerMTok),
				Completion: "0",
				Request:    "0",
			},
			TopProvider:         adapter.TopProvider{ContextLength: e.contextLen},
			SupportedParameters: []string{"encoding_format", "dimensions"},
		})
	}
	return out
}

// Embeddings performs one OpenAI-compatible /embeddings round-trip against DeepInfra, injecting
// the seam-resolved bearer credential at egress (the secret materializes only here). It applies
// the descriptor's request field-map (identity for DeepInfra) and returns the OpenAI-shaped
// response verbatim. It computes NO cost — the returned usage holds relayed token counts only.
func (a *Adapter) Embeddings(ctx context.Context, in adapter.EmbeddingsRequest) (adapter.EmbeddingsResponse, error) {
	m, err := in.ToMap()
	if err != nil {
		return adapter.EmbeddingsResponse{}, err
	}
	oc := a.Descriptor().OpenAICompat
	m = adapter.MapRequest(m, oc.FieldMap, oc.UnsupportedParams)
	body, err := json.Marshal(m)
	if err != nil {
		return adapter.EmbeddingsResponse{}, err
	}

	desc := a.Descriptor()
	u := a.baseURL() + EmbeddingsPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return adapter.EmbeddingsResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if secret, ok := adapter.ProviderCredential(ctx); ok {
		adapter.ApplyAuth(req, desc.Auth, secret)
	}
	resp, err := a.httpClient().Do(req)
	if err != nil {
		return adapter.EmbeddingsResponse{}, fmt.Errorf("deepinfra: post embeddings: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return adapter.EmbeddingsResponse{}, adapter.NewProviderError(Slug, resp.StatusCode, fmt.Errorf("deepinfra: embeddings -> %d: %s", resp.StatusCode, strings.TrimSpace(string(raw))))
	}
	var out adapter.EmbeddingsResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return adapter.EmbeddingsResponse{}, fmt.Errorf("deepinfra: decode embeddings: %w", err)
	}
	return out, nil
}

// Compile-time assertion that DeepInfra implements the optional embeddings capability.
var _ adapter.EmbeddingsProvider = (*Adapter)(nil)
