package adapter

import (
	"context"
	"encoding/json"
)

// embeddings.go adds an OPTIONAL adapter capability: an OpenAI-compatible /embeddings
// round-trip. It is NOT part of the core Provider interface (which stays the pure
// chat-translation surface, asserted by boundary_test) — a vendor adapter MAY additionally
// implement EmbeddingsProvider, and the router type-asserts for it. A model whose serving
// vendor does not implement it is not embeddings-routable (the gateway returns a clean 4xx).
//
// BOUNDARY (identical to the rest of this package): an EmbeddingsProvider TALKS to a vendor;
// it NEVER meters. The returned Usage carries relayed token counts only — the in-repo meter
// prices + records them at egress through a SEPARATE seam. No embeddings type here carries
// cost, is_byok, balance, wallet, ledger, tenant, or account fields.

// EmbeddingsProvider is the OPTIONAL embeddings capability. An adapter that serves embedding
// models implements it in addition to Provider; the router discovers it by type assertion, so
// a chat-only vendor is unaffected (it simply is not embeddings-routable). Like every adapter
// method, Embeddings is a pure translation between freerouter's OpenAI surface and one vendor's
// OpenAI-compatible /embeddings endpoint — it meters, prices, stores, and resolves nothing.
type EmbeddingsProvider interface {
	// Embeddings performs one OpenAI-compatible /embeddings round-trip against the vendor,
	// injecting the seam-resolved credential from ctx (adapter.ProviderCredential) and
	// returning the vendor's OpenAI-shaped response verbatim. It computes no cost.
	Embeddings(ctx context.Context, req EmbeddingsRequest) (EmbeddingsResponse, error)
}

// EmbeddingsRequest is the OpenAI/OpenRouter-compatible embeddings request (oracle
// POST /embeddings). Input is raw JSON so it carries EITHER a string OR an array of strings
// (or token arrays) unchanged — the oracle allows all three and the adapter reshapes none of
// it. Extra carries any remaining field verbatim so nothing a drop-in client sends is dropped.
type EmbeddingsRequest struct {
	Model          string          `json:"model"`
	Input          json.RawMessage `json:"input"`
	EncodingFormat string          `json:"encoding_format,omitempty"`
	Dimensions     *int            `json:"dimensions,omitempty"`
	Extra          map[string]any  `json:"-"`
}

// ToMap renders the request as a generic JSON object (typed fields + Extra merged), the form
// the data-driven field-map operates on before egress. Extra keys never override a typed key.
func (r EmbeddingsRequest) ToMap() (map[string]any, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	for k, v := range r.Extra {
		if _, exists := out[k]; !exists {
			out[k] = v
		}
	}
	return out, nil
}

// EmbeddingsResponse mirrors object:"list" (oracle POST /embeddings 200). Usage holds relayed
// token counts only; no cost/is_byok (those are the meter's, attached downstream at egress).
type EmbeddingsResponse struct {
	Object string      `json:"object"` // "list"
	Data   []Embedding `json:"data"`
	Model  string      `json:"model"`
	Usage  *Usage      `json:"usage,omitempty"`
}

// Embedding is one vector in the response. Embedding is raw JSON so it carries EITHER a
// []float array OR a base64 string (per encoding_format) unchanged.
type Embedding struct {
	Object    string          `json:"object"` // "embedding"
	Index     int             `json:"index"`
	Embedding json.RawMessage `json:"embedding"`
}
