package catalog

// auto.go is the deterministic "auto-router" candidate selection (OpenRouter-parity epic #1,
// outcome E; design routing-engine.md §4), now USAGE-INFORMED (freerouter-87a). It is still not
// the real OpenRouter auto-router (which ranks by trailing 7-day spend + prompt classification),
// but it is no longer price-only: candidates are ranked by a RECENT-USAGE popularity signal
// (per-model request volume), tie-broken by price and registration order, filtered to the models
// whose endpoints can serve the request. The router (internal/core/routing.go) derives the signal
// read-only from the meter's recorded usage (behind the Meter.Usage read seam — never metering/
// internals) and passes it in; catalog itself imports no usage source, staying a pure ranker. It
// then sets the chosen ids as RouteSpec.Models so the SAME resolve + fallback machinery (outcomes
// B/D) applies and the response echoes the REAL served model — never the literal "openrouter/auto".
//
// COLD START: when the signal is nil/empty or no candidate has any recorded usage yet (a fresh
// deployment), every popularity score is 0 and the ranking degenerates EXACTLY to the prior
// cheapest-first price heuristic — so auto still works before any usage accumulates.
//
// PURITY: like Resolve, AutoCandidates takes only the read lock and reads a consistent snapshot;
// no I/O, no clock. Given the same catalog + params + signal it always returns the same ordered ids.

import "sort"

// UsageSignal is a per-model recent-usage popularity score: model id → recent request count,
// derived read-only from the meter's recorded usage over a recent window (see routing.go's
// autoUsageSignal). A nil/absent entry scores 0 (no recorded usage → cold-start tail). It is a
// plain map alias so the caller can build it without a catalog constructor, and catalog reads it
// as an opaque ranking input — it holds no meter/ledger concepts, keeping the ranker decoupled
// from the usage source.
type UsageSignal = map[string]int

// AutoModelIDs recognized as the "let freerouter pick" pseudo-model. Both map to the same
// heuristic. (OpenRouter exposes "openrouter/auto" and the "-beta" channel alias.)
var autoModelAliases = map[string]struct{}{
	"openrouter/auto":      {},
	"openrouter/auto-beta": {},
}

// IsAutoModel reports whether a requested model id is the auto-router pseudo-model (any recognized
// alias). The router calls this to decide whether to expand the request into auto candidates
// instead of resolving the literal id.
func IsAutoModel(modelID string) bool {
	_, ok := autoModelAliases[modelID]
	return ok
}

// AutoCandidates returns up to maxN base model ids for an "openrouter/auto" request, ranked
// USAGE-INFORMED, so RouteSpec.Models = these ids applies the ordinary resolver + fallback. A
// model is a candidate when it has at least one CHAT-CAPABLE endpoint that supports the requested
// params; its cheapest such endpoint's completion price is the price tie-breaker. maxN <= 0 uses
// a sane default cap.
//
// Ranking is a composite HEURISTIC (not the real 7-day-spend auto-router): candidates are ordered
// by recent popularity DESC (signal[id], the model's recent request count), tie-broken by price
// ASC, then registration order — so a capable, popular model wins over a merely cheaper one, and
// among equally-popular models the cheaper serves. When no candidate has any recorded usage (a
// fresh deployment, or an empty/nil signal), all scores are 0 and this reduces EXACTLY to the
// cheapest-first price heuristic (cold-start fallback). Endpoint-level health (throughput/uptime,
// epic #3) is NOT applied here — the resolver already sorts ENDPOINTS within each chosen model by
// health downstream, so auto keeps to model SELECTION and leaves endpoint choice to Resolve.
//
// If the catalog yields no candidate (empty catalog, or nothing chat-capable/param-compatible) it
// returns nil — the caller degrades to a hardcoded default set so a request never fails on routing
// infra. signal is read-only (never mutated) and may be nil.
func (c *Catalog) AutoCandidates(params RequestedParams, maxN int, signal UsageSignal) []string {
	if maxN <= 0 {
		maxN = defaultAutoCap
	}

	c.mu.RLock()
	defer c.mu.RUnlock()

	type ranked struct {
		id    string
		pop   int     // recent request count (popularity signal); 0 when no recorded usage
		price float64 // cheapest servable completion price (the tie-breaker)
		order int     // registration order, the deterministic final tie-breaker
	}
	var cands []ranked
	for i, id := range c.order {
		eps := c.byModel[id]
		if eps == nil || len(eps.list) == 0 {
			continue
		}
		best, ok := cheapestServable(eps.list, params)
		if !ok {
			continue
		}
		cands = append(cands, ranked{id: id, pop: signal[id], price: best, order: i})
	}

	// Composite order: most-popular first (usage-informed); ties broken by cheapest price, then
	// registration order — deterministic. With no usage (all pop == 0) this is exactly the prior
	// cheapest-first price ranking, so a cold-start deployment behaves as before.
	sort.SliceStable(cands, func(a, b int) bool {
		if cands[a].pop != cands[b].pop {
			return cands[a].pop > cands[b].pop
		}
		if cands[a].price != cands[b].price {
			return cands[a].price < cands[b].price
		}
		return cands[a].order < cands[b].order
	})

	if len(cands) > maxN {
		cands = cands[:maxN]
	}
	out := make([]string, 0, len(cands))
	for _, r := range cands {
		out = append(out, r.id)
	}
	return out
}

// defaultAutoCap bounds how many models an auto request fans out to. Small: auto is a
// cheapest-that-works pick, and each extra candidate is one more fallback hop.
const defaultAutoCap = 3

// cheapestServable returns the lowest completion price (per-MTok) among endpoints that are
// chat-capable AND compatible with the requested params, and whether any qualified. It is the
// per-model rank key for AutoCandidates.
func cheapestServable(eps []Endpoint, params RequestedParams) (float64, bool) {
	best := 0.0
	found := false
	for _, e := range eps {
		if !e.ChatCapable() || !autoParamCompatible(e, params) {
			continue
		}
		p := perTokenToPerMTok(e.Price.Completion)
		if !found || p < best {
			best = p
			found = true
		}
	}
	return best, found
}

// ChatCapable reports whether an endpoint can serve a chat completion. The heuristic is lenient:
// an endpoint qualifies unless it DECLARES output modalities that exclude "text" (freerouter only
// routes chat today, and most adapters leave modalities unset). This is deliberately minimal —
// richer capability classification is deferred with the rest of the real auto-router. Exported so
// the chat router can reject a DIRECT request for a non-chat model (embedding/image/speech) with a
// clean 4xx before reserving, instead of egressing and returning an opaque 502 (freerouter-45f).
func (e Endpoint) ChatCapable() bool {
	mods := e.Model.Architecture.OutputModalities
	if len(mods) == 0 {
		return true // undeclared → assume chat-capable (the common case for onboarded adapters)
	}
	for _, m := range mods {
		if m == "text" {
			return true
		}
	}
	return false
}

// autoParamCompatible reports whether an endpoint supports the request's params for auto ranking.
// Lenient by design: an endpoint that declares NO supported params (unknown) is NOT excluded (we
// cannot prove incompatibility, and excluding every undeclared adapter would gut auto). Only an
// endpoint that declares a non-empty param set MISSING a requested param is excluded.
func autoParamCompatible(e Endpoint, params RequestedParams) bool {
	if len(params.Names) == 0 || len(e.SupportedParams) == 0 {
		return true
	}
	return subset(params.Names, e.SupportedParams)
}
