package together

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// embeddings.go adds Together's OPTIONAL adapter.EmbeddingsProvider capability: an
// OpenAI-compatible POST /embeddings round-trip against Together's /v1/embeddings, plus a
// curated list of real embedding models with the operator's declared LIST PRICE. Together
// serves embeddings through the same OpenAI-shaped surface as chat (bearer auth), so this
// reuses the descriptor's auth exactly like Chat.
//
// BOUNDARY (identical to every adapter): this NEVER meters. The curated prices are DISPLAY
// metadata; the in-repo meter settles embeddings by INPUT tokens against them via
// catalog.ListPriceToMeterPrice. Never "0" while billable.

// EmbeddingsPath is Together's embeddings path beneath the /v1 base.
const EmbeddingsPath = "/embeddings"

// curatedEmbeddingModel is one curated embedding entry: the canonical author-namespaced id
// (== the vendor egress id, POSTed verbatim), and the vendor's REAL published list price as a
// USD-per-token decimal string. Embeddings price on input tokens only.
type curatedEmbeddingModel struct {
	id          string
	name        string
	contextLen  int
	inputPerTok string
}

// curatedEmbeddingModels is Together's curated embedding catalog. Prices are Together's
// published embeddings rates (https://www.together.ai/pricing): M2-BERT-80M-8K-Retrieval at
// $0.008/1M and BGE-Large-EN-v1.5 at $0.02/1M input tokens, expressed here per-token. Never
// "0" while billable.
var curatedEmbeddingModels = []curatedEmbeddingModel{
	{id: "togethercomputer/m2-bert-80M-8k-retrieval", name: "M2-BERT 80M 8K Retrieval", contextLen: 8192, inputPerTok: "0.000000008"},
	{id: "BAAI/bge-large-en-v1.5", name: "BAAI bge-large-en v1.5", contextLen: 512, inputPerTok: "0.00000002"},
}

// embeddingModels returns the curated embedding models NORMALIZED to the oracle Model shape,
// each stamped with the operator's declared LIST PRICE (input dimension only). Appended to the
// curated chat catalog so the model→endpoints/price index routes + prices them.
func embeddingModels() []adapter.Model {
	out := make([]adapter.Model, 0, len(curatedEmbeddingModels))
	for _, e := range curatedEmbeddingModels {
		out = append(out, adapter.Model{
			ID:            e.id,
			CanonicalSlug: e.id,
			Name:          e.name,
			ContextLength: e.contextLen,
			Architecture: adapter.Architecture{
				InputModalities:  []string{"text"},
				OutputModalities: []string{"embedding"},
				Tokenizer:        "Other",
			},
			Pricing: adapter.Pricing{
				Prompt:     e.inputPerTok,
				Completion: "0",
				Request:    "0",
			},
			TopProvider:         adapter.TopProvider{ContextLength: e.contextLen},
			SupportedParameters: []string{"encoding_format", "dimensions"},
		})
	}
	return out
}

// Embeddings performs one OpenAI-compatible /embeddings round-trip against Together, injecting
// the seam-resolved bearer credential at egress (the secret materializes only here). It returns
// the OpenAI-shaped response verbatim and computes NO cost — relayed token counts only.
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
		return adapter.EmbeddingsResponse{}, fmt.Errorf("together: post embeddings: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return adapter.EmbeddingsResponse{}, adapter.NewProviderError(Slug, resp.StatusCode, fmt.Errorf("together: embeddings -> %d: %s", resp.StatusCode, strings.TrimSpace(string(raw))))
	}
	var out adapter.EmbeddingsResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return adapter.EmbeddingsResponse{}, fmt.Errorf("together: decode embeddings: %w", err)
	}
	return out, nil
}

// Compile-time assertion that Together implements the optional embeddings capability.
var _ adapter.EmbeddingsProvider = (*Adapter)(nil)
