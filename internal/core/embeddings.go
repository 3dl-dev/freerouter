package core

// embeddings.go is freerouter's METERED embeddings egress path (POST /embeddings, oracle
// POST /embeddings). It reuses the SAME un-bypassable machinery as chat — Resolve tenant →
// EstimateMicro → Reserve (one hold) → Credential → reservation-gated egress → Settle | Release
// — so an embeddings request is metered exactly like a completion, billed by INPUT tokens
// (embeddings have no completion tokens). Egress is reachable ONLY through meteredEgress
// (egress.go), which cannot be constructed without the opaque reservation, so no embeddings
// token leaves un-metered (the same C-6 structural guarantee routing.go relies on).
//
// The embeddings capability is OPTIONAL per adapter (adapter.EmbeddingsProvider): the router
// filters the model's endpoints to those that implement it BEFORE reserving, so a model whose
// vendor does not serve embeddings is a clean 404 with no reservation taken. The wire shapes
// mirror the OpenRouter oracle POST /embeddings request/response.

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"sync"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// EmbeddingsRequest mirrors the oracle POST /embeddings request. Input is raw JSON so it
// carries EITHER a string OR an array of strings/tokens unchanged (the oracle allows both).
// Any other field a client sends is captured into Extra so nothing is dropped before egress.
type EmbeddingsRequest struct {
	Model          string          `json:"model"`
	Input          json.RawMessage `json:"input"`
	EncodingFormat string          `json:"encoding_format,omitempty"`
	Dimensions     *int            `json:"dimensions,omitempty"`

	// Extra carries every other field verbatim (provider, input_type, user, …). Populated by
	// UnmarshalJSON so a drop-in embeddings request loses nothing before the descriptor field-map.
	Extra map[string]any `json:"-"`
}

// UnmarshalJSON decodes the typed fields AND captures every other top-level key into Extra.
func (r *EmbeddingsRequest) UnmarshalJSON(data []byte) error {
	type alias EmbeddingsRequest
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*r = EmbeddingsRequest(a)

	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	known := embeddingsRequestKnownKeys()
	extra := make(map[string]any)
	for k, v := range all {
		if _, isKnown := known[k]; isKnown {
			continue
		}
		var val any
		if err := json.Unmarshal(v, &val); err != nil {
			return err
		}
		extra[k] = val
	}
	if len(extra) > 0 {
		r.Extra = extra
	}
	return nil
}

var (
	embReqKeysOnce sync.Once
	embReqKeys     map[string]struct{}
)

func embeddingsRequestKnownKeys() map[string]struct{} {
	embReqKeysOnce.Do(func() {
		embReqKeys = map[string]struct{}{}
		rt := reflect.TypeOf(EmbeddingsRequest{})
		for i := 0; i < rt.NumField(); i++ {
			name := strings.Split(rt.Field(i).Tag.Get("json"), ",")[0]
			if name == "" || name == "-" {
				continue
			}
			embReqKeys[name] = struct{}{}
		}
	})
	return embReqKeys
}

// EmbeddingsResponse mirrors object:"list" (oracle POST /embeddings 200). It carries ONLY oracle
// fields (object, data, model, usage, id) — notably NO freerouter_metadata, which is not an
// oracle embeddings-response field. Usage carries the token envelope PLUS the seam's settled
// cost/is_byok (the moat), relayed verbatim — freerouter computes neither.
type EmbeddingsResponse struct {
	ID     string          `json:"id,omitempty"`
	Object string          `json:"object"` // "list"
	Data   []EmbeddingData `json:"data"`
	Model  string          `json:"model"`
	Usage  EmbeddingsUsage `json:"usage"`
}

// EmbeddingData is one embedding vector. Embedding is raw JSON so it relays EITHER a []float
// array OR a base64 string (per encoding_format) unchanged.
type EmbeddingData struct {
	Object    string          `json:"object"` // "embedding"
	Index     int             `json:"index"`
	Embedding json.RawMessage `json:"embedding"`
}

// EmbeddingsUsage is the embeddings token envelope with the moat cost/is_byok. Embeddings bill
// on INPUT tokens only, so there is no completion_tokens field (which the oracle embeddings
// usage schema also omits). cost/is_byok are the meter's authoritative settled numbers.
type EmbeddingsUsage struct {
	PromptTokens int     `json:"prompt_tokens"`
	TotalTokens  int     `json:"total_tokens"`
	Cost         float64 `json:"cost"`
	IsBYOK       bool    `json:"is_byok"`
}

// handleEmbeddings serves POST /embeddings on the metered path. It resolves the model's
// embeddings-capable endpoints, sizes and takes ONE reservation, then runs the buffered
// fallback loop over that single reservation — settling exactly once (input tokens) against the
// served endpoint or releasing exactly once on exhaustion. Mirrors nonStreamMetered's discipline
// so the metering-correctness invariants hold identically for embeddings.
func handleEmbeddings(w http.ResponseWriter, r *http.Request, cfg *Config) {
	var req EmbeddingsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}
	if len(req.Input) == 0 || string(req.Input) == "null" {
		writeAPIError(w, http.StatusBadRequest, "input is required")
		return
	}
	if req.Model == "" {
		writeAPIError(w, http.StatusBadRequest, "model is required")
		return
	}
	// Embeddings require the routing gateway (catalog + meter). A read-only / stub gateway has
	// no endpoints to route to and no meter to bill through.
	if !cfg.metered() {
		writeAPIError(w, http.StatusServiceUnavailable, "embeddings are not available on this gateway")
		return
	}

	ctx := r.Context()
	tok, _ := bearerToken(r)
	tenant, err := cfg.Meter.Resolve(ctx, tok)
	if err != nil {
		writeMeterError(w, err)
		return
	}

	// Resolve the model's endpoints and keep only those whose adapter implements the optional
	// embeddings capability. Done BEFORE any reservation so a non-embeddings model is a clean
	// 404 with nothing metered (un-bypassability: no egress, and here not even a reserve).
	eps, ok := cfg.Catalog.Endpoints(req.Model)
	if !ok {
		writeAPIError(w, http.StatusNotFound, "no endpoints found for model "+req.Model)
		return
	}
	capable := embeddingsCapableEndpoints(eps)
	if len(capable) == 0 {
		writeAPIError(w, http.StatusNotFound, "model "+req.Model+" does not support embeddings")
		return
	}

	// Size the reservation to the worst-case candidate (the meter delta-settles down to the
	// actual served input cost), then Reserve ONCE before any egress. A depleted wallet / budget
	// returns 402 HERE — never masked by fallback.
	inputEst := estimateEmbeddingInputTokens(req)
	est, err := worstCaseEmbedEstimate(ctx, cfg.Meter, tenant, capable, req.Model, inputEst)
	if err != nil {
		writeMeterError(w, err)
		return
	}
	res, err := cfg.Meter.Reserve(ctx, tenant, est)
	if err != nil {
		writeMeterError(w, err)
		return
	}

	areq := adapter.EmbeddingsRequest{
		Model:          req.Model,
		Input:          req.Input,
		EncodingFormat: req.EncodingFormat,
		Dimensions:     req.Dimensions,
		Extra:          req.Extra,
	}

	var termErr error
	exhausted := false
	n := len(capable)
	for i := 0; i < n; i++ {
		ep := capable[i]
		hasNext := i < n-1

		// Send THIS candidate its vendor-native wire id, not the catalog id (freerouter-45f).
		areq.Model = ep.EgressModelID

		cred, err := cfg.Meter.Credential(ctx, tenant, ep.Vendor)
		if err != nil {
			// A missing/unconfigured provider credential is fallbackable (try the next vendor).
			termErr = err
			if hasNext {
				continue
			}
			exhausted = true
			break
		}

		egress := openEgress(ctx, cfg.Meter, res, cred, ep.Provider)
		resp, err := egress.embeddings(areq)
		if err != nil {
			termErr = err
			if hasNext && shouldFallback(err) {
				continue
			}
			exhausted = shouldFallback(err)
			break
		}

		// SUCCESS: bill by INPUT tokens. Prefer the provider-reported prompt_tokens; fall back to
		// the pre-call estimate so a request is always metered even if the vendor omits usage.
		inTok := inputEst
		if resp.Usage != nil && resp.Usage.PromptTokens > 0 {
			inTok = resp.Usage.PromptTokens
		}
		settled, serr := egress.settle(frmeter.Usage{
			InputTokens:  inTok,
			OutputTokens: 0, // embeddings have no completion tokens — billed on input only
			ModelID:      ep.Model.ID,
			Vendor:       ep.Vendor,
		})
		if serr != nil {
			writeMeterError(w, serr)
			return
		}
		cfg.accrueProviderEarning(ep.Vendor, settled)

		writeJSON(w, http.StatusOK, buildEmbeddingsResponse(completionID(cfg, egress), ep.Model.ID, resp, inTok, settled))
		return
	}

	// Exhausted every candidate (or hit a terminal error). Release the reservation exactly once —
	// nothing settled, so the wallet returns to its exact pre-request balance.
	cfg.Meter.Release(ctx, res) //nolint:errcheck // best-effort full refund; nothing was billed
	if exhausted {
		writeAPIError(w, http.StatusBadGateway, "all providers failed")
		return
	}
	writeAttemptError(w, termErr)
}

// embeddingsCapableEndpoints keeps only the endpoints whose adapter implements the optional
// adapter.EmbeddingsProvider capability, preserving order (so provider registration order / the
// resolver's ordering is honored across the fallback loop).
func embeddingsCapableEndpoints(eps []catalog.Endpoint) []catalog.Endpoint {
	out := make([]catalog.Endpoint, 0, len(eps))
	for _, ep := range eps {
		if _, ok := ep.Provider.(adapter.EmbeddingsProvider); ok {
			out = append(out, ep)
		}
	}
	return out
}

// worstCaseEmbedEstimate sizes the single reservation to the most expensive candidate, pricing
// each by its composite endpoint key (vendor|modelID) and falling back to the bare model id.
// A free (zero-price) model legitimately estimates 0 — that is not an error.
func worstCaseEmbedEstimate(ctx context.Context, m frmeter.Meter, tenant frmeter.TenantRef, candidates []catalog.Endpoint, modelID string, inputEst int) (int64, error) {
	var maxEst int64
	priced := false
	for _, ep := range candidates {
		e, err := m.EstimateMicro(ctx, tenant, ep.Key, inputEst)
		if err != nil {
			continue
		}
		priced = true
		if e > maxEst {
			maxEst = e
		}
	}
	if priced {
		return maxEst, nil
	}
	return m.EstimateMicro(ctx, tenant, modelID, inputEst)
}

// estimateEmbeddingInputTokens is a trivial pre-call token estimate over the request input
// (word count across the string(s)); Settle trues it up to the provider-reported count, so an
// approximation is fine. freerouter computes no billed price here.
func estimateEmbeddingInputTokens(req EmbeddingsRequest) int {
	n := 0
	// input is string OR []string OR token arrays — count words across any string content,
	// tolerant of shape (a token-array input still yields a sensible non-zero floor below).
	var s string
	if json.Unmarshal(req.Input, &s) == nil {
		n = len(strings.Fields(s))
	} else {
		var arr []string
		if json.Unmarshal(req.Input, &arr) == nil {
			for _, e := range arr {
				n += len(strings.Fields(e))
			}
		}
	}
	if n == 0 {
		n = 1
	}
	return n
}

// buildEmbeddingsResponse shapes the seam-settled result onto the oracle embeddings response.
// It relays the provider's vectors verbatim (normalizing each item's object to "embedding") and
// attaches the meter's settled cost/is_byok — freerouter computes neither.
func buildEmbeddingsResponse(id, servedModelID string, resp adapter.EmbeddingsResponse, inTok int, settled frmeter.SettledUsage) EmbeddingsResponse {
	data := make([]EmbeddingData, len(resp.Data))
	for i, d := range resp.Data {
		data[i] = EmbeddingData{Object: "embedding", Index: d.Index, Embedding: d.Embedding}
	}
	return EmbeddingsResponse{
		ID:     id,
		Object: "list",
		Data:   data,
		Model:  servedModelID,
		Usage: EmbeddingsUsage{
			PromptTokens: inTok,
			TotalTokens:  inTok,
			Cost:         settled.CostUSD,
			IsBYOK:       settled.IsBYOK,
		},
	}
}
