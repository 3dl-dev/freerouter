package core

// usage.go serves freerouter's LIVE USAGE FEED: the two tenant-authenticated read
// endpoints that mirror the OpenRouter oracle's wallet + per-request usage lookups
// (oracle §1.6 GET /generation, §1.7 GET /credits). Each handler is a SEAM READ into the
// LINKED meter's store — Meter.Balance and Meter.Generation — shape-translated to the
// oracle JSON. freerouter defines NO usage table and NO balance column: these handlers
// compute nothing and store nothing; they relay the linked ledger's authoritative numbers
// (contract CONTRACT-USAGE-1/2). Both are stateless — requireTenant re-resolves the Bearer
// key on every request; the tenant read is scoped to that resolved node.

import (
	"net/http"
	"strconv"
	"time"

	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// CreditsResponse mirrors the oracle GET /credits wallet read (§1.7) inside a `data`
// envelope. MOAT-DIVERGE: the balance is the REQUESTING tenant's nested per-pool µUSD
// sub-wallet on its resolved billing terminus, not one root wallet. total_credits carries
// the spendable remaining balance (USD). The oracle's lifetime credit/usage split
// (total_usage) is the aggregated activity dashboard — explicitly 0.2 (CONTRACT-USAGE-3) —
// so it is OMITTED rather than fabricated; every field here is sourced from the seam.
type CreditsResponse struct {
	Data CreditsData `json:"data"`
}

// CreditsData is the balance the seam read returned, translated to USD for display. The
// raw µUSD + billing terminus are kept so the number stays traceable to the linked store.
type CreditsData struct {
	TotalCredits     float64          `json:"total_credits"`
	BalanceMicro     int64            `json:"balance_micro"`
	BillingAccountID string           `json:"billing_account_id"`
	Pools            map[string]int64 `json:"pools,omitempty"`
}

// GenerationResponse mirrors the oracle GET /generation?id= per-request lookup (§1.6)
// inside a `data` envelope. MOAT-DIVERGE: it is backed by a linked in-process ledger read
// (Meter.Generation), not an OpenRouter-owned usage store — freerouter stands up no usage
// table of its own.
type GenerationResponse struct {
	Data GenerationData `json:"data"`
}

// GenerationData carries the per-request cost/tokens the linked meter recorded for one
// completion, in the oracle GET /generation `data` field names (parity epic #5). total_cost
// and usage both echo the settled cost; freerouter never recomputes it.
//
// The oracle `data` object declares ~40 fields. freerouter emits the ones it can source
// TRUTHFULLY from the ledger record (id/model/provider_name/tokens/native_tokens/cost/
// is_byok/created_at). The many telemetry/provenance fields it does not measure are
// SHAPED-NULLABLE — emitted as JSON null (a `null` pointer), which the oracle allows for
// each (every one is typed `[…, null]`) — never fabricated. Which need which source:
//   - latency / moderation_latency / generation_time  → endpoint telemetry (epic #3)
//   - native_tokens_reasoning / _cached / _completion_images, cache_discount → token-detail
//     accounting freerouter does not split today
//   - the request-provenance fields (origin/user_agent/http_referer/router/preset_id/…) →
//     not captured on the metered read path
//
// The two oracle-required NON-nullable strings freerouter cannot source (`origin`,
// `data_region`) are OMITTED and tracked in the parity ratchet's accepted-missing baseline.
type GenerationData struct {
	// Truthful reads from the ledger record.
	ID               string  `json:"id"`
	Model            string  `json:"model"`
	ProviderName     *string `json:"provider_name"`
	CreatedAt        string  `json:"created_at"`
	TokensPrompt     int     `json:"tokens_prompt"`
	TokensCompletion int     `json:"tokens_completion"`
	// native_tokens_* are the provider-reported counts; freerouter's recorded input/output
	// tokens ARE the native counts (relayed from the upstream usage envelope), so prompt/
	// completion are real. The split-out reasoning/cached/image counts are not tracked → null.
	NativeTokensPrompt           int     `json:"native_tokens_prompt"`
	NativeTokensCompletion       int     `json:"native_tokens_completion"`
	NativeTokensReasoning        *int    `json:"native_tokens_reasoning"`
	NativeTokensCached           *int    `json:"native_tokens_cached"`
	NativeTokensCompletionImages *int    `json:"native_tokens_completion_images"`
	TotalCost                    float64 `json:"total_cost"`
	Usage                        float64 `json:"usage"`
	IsBYOK                       bool    `json:"is_byok"`

	// Shaped-nullable, unmeasured today (see the type doc). All are nil → JSON null.
	FinishReason          *string  `json:"finish_reason"`
	NativeFinishReason    *string  `json:"native_finish_reason"`
	UpstreamID            *string  `json:"upstream_id"`
	UpstreamInferenceCost *float64 `json:"upstream_inference_cost"`
	CacheDiscount         *float64 `json:"cache_discount"`
	AppID                 *int     `json:"app_id"`
	Streamed              *bool    `json:"streamed"`
	Cancelled             *bool    `json:"cancelled"`
	Latency               *float64 `json:"latency"`
	ModerationLatency     *float64 `json:"moderation_latency"`
	GenerationTime        *float64 `json:"generation_time"`
	ServiceTier           *string  `json:"service_tier"`
	NumMediaPrompt        *int     `json:"num_media_prompt"`
	NumInputAudioPrompt   *int     `json:"num_input_audio_prompt"`
	NumMediaCompletion    *int     `json:"num_media_completion"`
	NumSearchResults      *int     `json:"num_search_results"`
	NumFetches            *int     `json:"num_fetches"`
	WebSearchEngine       *string  `json:"web_search_engine"`
	ExternalUser          *string  `json:"external_user"`
	APIType               *string  `json:"api_type"`
	PresetID              *string  `json:"preset_id"`
	Router                *string  `json:"router"`
	ProviderResponses     []any    `json:"provider_responses"`
	UserAgent             *string  `json:"user_agent"`
	HTTPReferer           *string  `json:"http_referer"`
	WorkspaceID           *string  `json:"workspace_id"`
}

// handleCredits serves GET /credits — the tenant's sub-wallet balance, READ through the
// seam (Meter.Balance → linked BalanceStore) and shape-translated to the oracle envelope.
// freerouter holds no balance; it relays the linked store's number.
func handleCredits(m frmeter.Meter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		bal, err := m.Balance(r.Context(), t)
		if err != nil {
			writeMeterError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, CreditsResponse{Data: CreditsData{
			TotalCredits:     microToUSD(bal.BalanceMicro),
			BalanceMicro:     bal.BalanceMicro,
			BillingAccountID: bal.BillingAccountID,
			Pools:            bal.Pools,
		}})
	}
}

// handleGeneration serves GET /generation?id= — the per-request usage/cost for one
// completion, READ through the seam (Meter.Generation → linked ledger query). The lookup
// is scoped by the seam to the resolved tenant's own account, so a tenant cannot read
// another node's generation. A missing id is a local 400; an unknown id surfaces the
// seam's oracle-mirrored 404.
func handleGeneration(m frmeter.Meter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		id := r.URL.Query().Get("id")
		if id == "" {
			writeAPIError(w, http.StatusBadRequest, "query parameter id is required")
			return
		}
		g, err := m.Generation(r.Context(), t, id)
		if err != nil {
			writeMeterError(w, err)
			return
		}
		provider := g.Provider
		writeJSON(w, http.StatusOK, GenerationResponse{Data: GenerationData{
			ID:                     g.GenerationID,
			Model:                  g.ModelID,
			ProviderName:           &provider,
			CreatedAt:              g.Timestamp.UTC().Format(time.RFC3339),
			TokensPrompt:           g.InputTokens,
			TokensCompletion:       g.OutputTokens,
			NativeTokensPrompt:     g.InputTokens,
			NativeTokensCompletion: g.OutputTokens,
			TotalCost:              g.CostUSD,
			Usage:                  g.CostUSD,
			IsBYOK:                 g.IsBYOK,
			// All remaining oracle fields are shaped-nullable (unmeasured) → JSON null.
			// origin / data_region (required, non-nullable, unsourced) are omitted and
			// tracked in the parity ratchet baseline.
		}})
	}
}

// UsageListResponse mirrors the oracle activity/history feed (§2.4) inside a `data`
// envelope: the tenant's recent generations, newest first. MOAT-DIVERGE: it is backed
// by a linked in-process ledger LIST read (Meter.Usage → UsageQuery.ByAccount), scoped
// to the requesting (possibly nested) tenant's own account — freerouter stands up no
// activity/usage table (CONTRACT-USAGE-1/2/3). No total is computed here: the dashboard
// SUMS these ledger-owned per-request costs for its running-spend display; freerouter
// derives no figure.
type UsageListResponse struct {
	Data []UsageListItem `json:"data"`
}

// UsageListItem is one activity row, in the oracle's per-generation field names plus a
// created_at timestamp. Every value originates from the linked meter's recorded event;
// freerouter recomputes none of it.
type UsageListItem struct {
	ID               string  `json:"id"`
	Model            string  `json:"model"`
	ProviderName     string  `json:"provider_name"`
	TokensPrompt     int     `json:"tokens_prompt"`
	TokensCompletion int     `json:"tokens_completion"`
	TotalCost        float64 `json:"total_cost"`
	Usage            float64 `json:"usage"`
	CreatedAt        string  `json:"created_at"`
}

// defaultUsageListLimit is the activity-feed page size when the client sends no (or an
// out-of-range) limit. The linked library clamps a non-positive/oversized value too;
// this keeps the wire default explicit.
const defaultUsageListLimit = 50

// handleUsage serves GET /usage — the tenant's recent generations for the activity
// dashboard, READ through the seam (Meter.Usage → linked ledger LIST query). The listing
// is scoped by the seam to the resolved tenant's own account, so a tenant cannot list
// another node's activity. An optional `limit` query param caps the page (default 50).
// freerouter holds no activity store; it relays the linked ledger's events.
func handleUsage(m frmeter.Meter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		limit := defaultUsageListLimit
		if q := r.URL.Query().Get("limit"); q != "" {
			n, err := strconv.Atoi(q)
			if err != nil || n <= 0 {
				writeAPIError(w, http.StatusBadRequest, "query parameter limit must be a positive integer")
				return
			}
			limit = n
		}
		gens, err := m.Usage(r.Context(), t, limit)
		if err != nil {
			writeMeterError(w, err)
			return
		}
		items := make([]UsageListItem, 0, len(gens))
		for _, g := range gens {
			items = append(items, UsageListItem{
				ID:               g.GenerationID,
				Model:            g.ModelID,
				ProviderName:     g.Provider,
				TokensPrompt:     g.InputTokens,
				TokensCompletion: g.OutputTokens,
				TotalCost:        g.CostUSD,
				Usage:            g.CostUSD,
				CreatedAt:        g.Timestamp.UTC().Format(time.RFC3339),
			})
		}
		writeJSON(w, http.StatusOK, UsageListResponse{Data: items})
	}
}

// ── Grouped activity analytics (oracle GET /activity, parity epic #5) ────────────────────
//
// GET /activity is the 30-day GROUPED analytics counterpart to /usage's per-request list:
// the oracle groups by (date, model, endpoint) and sums tokens/requests/cost. freerouter
// derives the same grouping from the LINKED ledger's recorded events (Meter.Usage) — it
// stands up no analytics store; the aggregation is a pure fold over the seam-owned rows
// (CONTRACT-USAGE-1/2/3). reasoning_tokens is 0 (freerouter records no reasoning-token split;
// a truthful aggregate, not a stub), and endpoint_id is the served provider (freerouter mints
// no per-endpoint UUID). Populated from available usage events; telemetry gaps stay 0/absent.

// ActivityResponse mirrors the oracle GET /activity envelope {"data":[<activity item>...]}.
type ActivityResponse struct {
	Data []ActivityItem `json:"data"`
}

// ActivityItem mirrors one oracle `ActivityItem`: a per-(date,model,provider) rollup. Every
// field is a real aggregate of the linked ledger's events; freerouter recomputes no cost.
type ActivityItem struct {
	Date               string  `json:"date"`
	Model              string  `json:"model"`
	ModelPermaslug     string  `json:"model_permaslug"`
	EndpointID         string  `json:"endpoint_id"`
	ProviderName       string  `json:"provider_name"`
	Usage              float64 `json:"usage"`
	BYOKUsageInference float64 `json:"byok_usage_inference"`
	Requests           int     `json:"requests"`
	PromptTokens       int     `json:"prompt_tokens"`
	CompletionTokens   int     `json:"completion_tokens"`
	ReasoningTokens    int     `json:"reasoning_tokens"`
}

// activityScanLimit caps how many recent ledger events the grouping folds. The 30-day window
// the oracle groups over is not a seam parameter, so freerouter folds the recent events the
// seam returns; a later telemetry lane (epic #3) can add a real date-bounded query.
const activityScanLimit = 1000

// handleActivity serves GET /activity — the tenant's recent generations GROUPED by
// (date, model, provider), each row summing requests/tokens/cost. Stateless (requireTenant
// re-resolved the Bearer key); the grouping reads the linked ledger and derives no new figure.
func handleActivity(m frmeter.Meter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		gens, err := m.Usage(r.Context(), t, activityScanLimit)
		if err != nil {
			writeMeterError(w, err)
			return
		}
		type groupKey struct{ date, model, provider string }
		agg := make(map[groupKey]*ActivityItem)
		var order []groupKey
		for _, g := range gens {
			k := groupKey{g.Timestamp.UTC().Format("2006-01-02"), g.ModelID, g.Provider}
			it, ok := agg[k]
			if !ok {
				it = &ActivityItem{
					Date:           k.date,
					Model:          g.ModelID,
					ModelPermaslug: g.ModelID,
					EndpointID:     g.Provider,
					ProviderName:   g.Provider,
				}
				agg[k] = it
				order = append(order, k)
			}
			it.Requests++
			it.PromptTokens += g.InputTokens
			it.CompletionTokens += g.OutputTokens
			it.Usage += g.CostUSD
			if g.IsBYOK {
				it.BYOKUsageInference += g.CostUSD
			}
		}
		items := make([]ActivityItem, 0, len(order))
		for _, k := range order {
			items = append(items, *agg[k])
		}
		writeJSON(w, http.StatusOK, ActivityResponse{Data: items})
	}
}

// microToUSD is a pure unit translation (µUSD → USD) for display of a figure the linked
// ledger owns. It is NOT a billing computation — freerouter never derives a cost; the
// number originates from the seam and this only rescales it for the oracle JSON
// (translation in the proxy is allowed; storage/derivation is not — CONTRACT-USAGE-2).
func microToUSD(micro int64) float64 { return float64(micro) / 1_000_000 }
