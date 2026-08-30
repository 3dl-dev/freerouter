package core

// endpoints.go serves two READ-ONLY discovery surfaces over the provider catalog
// (OpenRouter-parity epic #5), both shaped to the oracle and both carrying NO metering /
// tenancy state — they are pure routing/display metadata:
//
//   - GET /models/:author/:slug/endpoints — the provider endpoints serving one model
//     (oracle `ListEndpointsResponse` / `PublicEndpoint`), sourced from catalog.ModelEndpoints.
//   - GET /providers — the distinct provider directory (oracle /providers item), sourced from
//     catalog.Providers.
//
// Fields freerouter cannot yet source truthfully are shaped-NULLABLE per the oracle and
// left null, never fabricated: per-endpoint uptime/latency/throughput need endpoint
// telemetry (epic #3). Quantization is now sourced (freerouter-49e closed the gap): it is
// emitted when the adapter declared a value and stays null (unknown) otherwise.

import (
	"fmt"
	"net/http"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/catalog/health"
)

// modelEndpointsResponse mirrors the oracle GET /models/:author/:slug/endpoints envelope:
// {"data": <ListEndpointsResponse>}.
type modelEndpointsResponse struct {
	Data listEndpointsData `json:"data"`
}

// listEndpointsData mirrors the oracle `ListEndpointsResponse`: the model envelope (from the
// canonical catalog row) plus the per-provider endpoint rows.
type listEndpointsData struct {
	ID           string               `json:"id"`
	Name         string               `json:"name"`
	Created      int64                `json:"created"`
	Description  string               `json:"description"`
	Architecture adapter.Architecture `json:"architecture"`
	Endpoints    []publicEndpoint     `json:"endpoints"`
}

// publicEndpoint mirrors the oracle `PublicEndpoint`: one provider's way to serve the model,
// with the facets the model page shows. Nullable telemetry (uptime/latency/throughput) and
// quantization are emitted as JSON null until their sources land (epics #3 / freerouter-49e).
type publicEndpoint struct {
	Name                    string           `json:"name"`
	ModelID                 string           `json:"model_id"`
	ModelName               string           `json:"model_name"`
	ContextLength           int              `json:"context_length"`
	Pricing                 publicPricing    `json:"pricing"`
	ProviderName            string           `json:"provider_name"`
	Tag                     string           `json:"tag"`
	Quantization            *string          `json:"quantization"`
	MaxCompletionTokens     *int             `json:"max_completion_tokens"`
	MaxPromptTokens         *int             `json:"max_prompt_tokens"`
	SupportedParameters     []string         `json:"supported_parameters"`
	SupportsImplicitCaching bool             `json:"supports_implicit_caching"`
	UptimeLast30m           *float64         `json:"uptime_last_30m"`
	UptimeLast5m            *float64         `json:"uptime_last_5m"`
	UptimeLast1d            *float64         `json:"uptime_last_1d"`
	LatencyLast30m          *percentileStats `json:"latency_last_30m"`
	ThroughputLast30m       *percentileStats `json:"throughput_last_30m"`
}

// publicPricing mirrors the oracle per-endpoint pricing object (LIST PRICE, USD-per-unit
// strings). prompt/completion are the oracle-required dimensions; the rest are emitted only
// when the adapter declared them.
type publicPricing struct {
	Prompt            string `json:"prompt"`
	Completion        string `json:"completion"`
	Request           string `json:"request,omitempty"`
	Image             string `json:"image,omitempty"`
	WebSearch         string `json:"web_search,omitempty"`
	InputCacheRead    string `json:"input_cache_read,omitempty"`
	InputCacheWrite   string `json:"input_cache_write,omitempty"`
	InternalReasoning string `json:"internal_reasoning,omitempty"`
}

// percentileStats mirrors the oracle `PercentileStats` (latency/throughput percentiles). It
// is MEASURED telemetry (epic #3); until then the endpoint carries a nil pointer → JSON null,
// which the public (unauthenticated) oracle capture also returns.
type percentileStats struct {
	P50 float64 `json:"p50"`
	P75 float64 `json:"p75"`
	P90 float64 `json:"p90"`
	P99 float64 `json:"p99"`
}

// handleModelEndpoints serves GET /models/:author/:slug/endpoints — the provider endpoints
// serving one model id, read from the catalog's multi-endpoint index. A model with no
// registered endpoints (or a stub gateway with no catalog) is a 404.
func handleModelEndpoints(w http.ResponseWriter, r *http.Request, cfg *Config) {
	modelID := r.PathValue("author") + "/" + r.PathValue("slug")
	if cfg.Catalog == nil {
		writeAPIError(w, http.StatusNotFound, "no endpoints for model "+modelID)
		return
	}
	canonical, eps, ok := cfg.Catalog.ModelEndpoints(modelID)
	if !ok {
		writeAPIError(w, http.StatusNotFound, "no endpoints for model "+modelID)
		return
	}
	out := listEndpointsData{
		ID:           canonical.ID,
		Name:         canonical.Name,
		Created:      canonical.Created,
		Description:  canonical.Description,
		Architecture: canonical.Architecture,
		Endpoints:    make([]publicEndpoint, 0, len(eps)),
	}
	for _, ep := range eps {
		// Overlay MEASURED telemetry (epic #3) from the optional health store, keyed by the
		// endpoint's stable key. Absent a store (or a not-yet-sampled endpoint) the facets stay
		// nil → JSON null, exactly the public (unauthenticated) oracle capture's shape.
		var snap *health.Snapshot
		if cfg.Health != nil {
			if s, ok := cfg.Health.Snapshot(ep.Key); ok {
				snap = &s
			}
		}
		out.Endpoints = append(out.Endpoints, toPublicEndpoint(ep, snap))
	}
	writeJSON(w, http.StatusOK, modelEndpointsResponse{Data: out})
}

// toPublicEndpoint shape-translates one catalog Endpoint into the oracle `PublicEndpoint`,
// overlaying the endpoint's MEASURED health snapshot (epic #3) when one exists. It reads only
// routing/display facets + non-billing telemetry; it computes no cost and stores nothing.
func toPublicEndpoint(ep catalog.Endpoint, snap *health.Snapshot) publicEndpoint {
	desc := ep.Provider.Descriptor()
	pe := publicEndpoint{
		Name:                fmt.Sprintf("%s | %s", desc.DisplayName, ep.Model.ID),
		ModelID:             ep.Model.ID,
		ModelName:           ep.Model.Name,
		ContextLength:       ep.ContextLength,
		Pricing:             toPublicPricing(ep.Price),
		ProviderName:        desc.DisplayName,
		Tag:                 ep.Vendor,
		SupportedParameters: ep.Model.SupportedParameters,
		// SupportsImplicitCaching defaults false (no per-endpoint cache capability sourced yet).
		// Uptime/Latency/Throughput stay nil → JSON null (endpoint telemetry, epic #3).
	}
	// Quantization: the adapter-declared per-endpoint quant (freerouter-49e). Emitted when
	// known; genuinely-unknown ("") stays nil → JSON null, matching the oracle's nullable shape.
	if ep.Quantization != "" {
		q := ep.Quantization
		pe.Quantization = &q
	}
	// Token ceilings from the model's declared top_provider facets (nullable per oracle).
	if mct := ep.Model.TopProvider.MaxCompletionTokens; mct > 0 {
		pe.MaxCompletionTokens = &mct
	}
	if ep.ContextLength > 0 {
		mp := ep.ContextLength
		pe.MaxPromptTokens = &mp
	}
	if pe.SupportedParameters == nil {
		pe.SupportedParameters = []string{}
	}
	// MEASURED telemetry (epic #3): populate uptime + latency/throughput percentiles from the
	// endpoint's rolling health snapshot. We hold ONE rolling window, so it fills uptime_last_30m
	// (the model page's headline uptime); the 5m/1d windows stay null until per-window retention
	// is added (a later refinement), which the oracle allows (nullable). A dimension with no
	// samples stays nil → JSON null rather than a fabricated zero.
	if snap != nil {
		if snap.UptimePct != nil {
			pe.UptimeLast30m = snap.UptimePct
		}
		if snap.Latency != nil {
			pe.LatencyLast30m = toPercentileStats(snap.Latency)
		}
		if snap.Throughput != nil {
			pe.ThroughputLast30m = toPercentileStats(snap.Throughput)
		}
	}
	return pe
}

// toPercentileStats maps a measured health.Percentiles into the oracle `PercentileStats` shape.
func toPercentileStats(p *health.Percentiles) *percentileStats {
	return &percentileStats{P50: p.P50, P75: p.P75, P90: p.P90, P99: p.P99}
}

// toPublicPricing maps an adapter's declared LIST PRICE to the oracle per-endpoint pricing.
func toPublicPricing(p adapter.Pricing) publicPricing {
	return publicPricing{
		Prompt:            p.Prompt,
		Completion:        p.Completion,
		Request:           p.Request,
		Image:             p.Image,
		WebSearch:         p.WebSearch,
		InputCacheRead:    p.InputCacheRead,
		InputCacheWrite:   p.InputCacheWrite,
		InternalReasoning: p.InternalReasoning,
	}
}

// providersResponse mirrors the oracle GET /providers envelope {"data":[<provider>...]}.
type providersResponse struct {
	Data []providerDirEntry `json:"data"`
}

// providerDirEntry mirrors one oracle /providers directory item. name/slug/privacy_policy_url
// are the oracle-required fields; the remaining URLs/locations are nullable and emitted null
// until the descriptor carries them (a provider-metadata breadth lane, epic #6).
type providerDirEntry struct {
	Name              string   `json:"name"`
	Slug              string   `json:"slug"`
	PrivacyPolicyURL  *string  `json:"privacy_policy_url"`
	TermsOfServiceURL *string  `json:"terms_of_service_url"`
	StatusPageURL     *string  `json:"status_page_url"`
	Headquarters      *string  `json:"headquarters"`
	Datacenters       []string `json:"datacenters"`
}

// handleProviders serves GET /providers — the distinct provider directory across the
// catalog. Each vendor's display name + slug are real; the policy/location fields it does
// not yet carry are shaped-null. Stub gateway (no catalog) → an empty, well-formed envelope.
func handleProviders(w http.ResponseWriter, _ *http.Request, cfg *Config) {
	out := []providerDirEntry{}
	if cfg.Catalog != nil {
		for _, d := range cfg.Catalog.Providers() {
			e := providerDirEntry{Name: d.DisplayName, Slug: d.Slug}
			if d.DataPolicy.TosURL != "" {
				u := d.DataPolicy.TosURL
				e.TermsOfServiceURL = &u
			}
			out = append(out, e)
		}
	}
	writeJSON(w, http.StatusOK, providersResponse{Data: out})
}

// handleProviderModelCounts serves GET /api/v1/providers/model-counts — a freerouter-NATIVE
// (non-oracle) side surface returning {"data": {<vendor slug>: <distinct model count>}}. It is
// kept OFF the oracle /providers item so that surface stays drop-in-parseable byte-for-byte; the
// web directory joins these counts to /providers by slug. The count is server-computed from the
// endpoint index because it cannot be derived client-side: a model id is namespaced by AUTHOR,
// not by the serving vendor, so an author-prefix join always reads 0 (freerouter-e36).
func handleProviderModelCounts(w http.ResponseWriter, _ *http.Request, cfg *Config) {
	counts := map[string]int{}
	if cfg.Catalog != nil {
		counts = cfg.Catalog.ModelCountsByVendor()
	}
	writeJSON(w, http.StatusOK, struct {
		Data map[string]int `json:"data"`
	}{Data: counts})
}
