package catalog

// resolve.go is the PURE routing decision function (OpenRouter-parity epic #1, outcome B).
// Given a RouteSpec (the requested model(s), the caller's provider preferences, which params
// the request uses, and a clock), it returns the ORDERED set of endpoints to try — index 0
// first, the rest as fallbacks. It is the heart of the router: everything upstream shapes a
// RouteSpec, everything downstream (outcome D) executes RouteResult.Candidates in order.
//
// PURITY (hard rule): Resolve performs NO I/O, NO metering, and reads NO wall-clock beyond
// spec.Now. It takes only the catalog read lock and reads a consistent snapshot of the
// endpoint index. Load-balance randomness is drawn from a SEEDABLE RNG (RouteSpec.Seed, else
// derived from spec.Now) so the decision is deterministic given its inputs — exhaustively
// testable, and safe to call concurrently with a hot Register.
//
// This file is intentionally self-contained (new functions only). It does NOT touch
// PriceSource/Register (outcome C's lane) so the merge stays trivial; it reuses the
// unexported perTokenToPerMTok helper already in catalog.go for per-MTok conversion.

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"strings"
	"time"
)

// ErrNoEndpoints is returned by Resolve when no endpoint survives resolution (unknown model,
// or every candidate filtered out). The caller (outcome D) maps it to a 404.
var ErrNoEndpoints = errors.New("catalog: no endpoint serves the requested model(s) under the given preferences")

// RouteSpec is the full input to a routing decision. It is a pure value: Resolve reads
// nothing else (beyond the catalog snapshot under the read lock).
type RouteSpec struct {
	// Models is the requested model id(s): primary first, then fallbacks (req.Model ++
	// req.Models). Each id MAY carry a ":variant" suffix (":nitro", ":floor", ":free", …),
	// which is desugared into per-model preferences before lookup.
	Models []string
	// Prefs mirrors the oracle request `provider` object (parseProviderPrefs decodes it).
	Prefs ProviderPrefs
	// Params is which parameters the request actually uses — consumed by require_parameters.
	Params RequestedParams
	// Now is the only clock Resolve may read (keeps it pure). Used to derive the load-balance
	// RNG seed when Seed is nil.
	Now time.Time
	// Seed makes the default load-balance deterministic. Non-nil → used verbatim (tests set
	// it); nil → derived from Now.UnixNano() (still pure: a function of the inputs).
	Seed *int64
}

// ProviderPrefs mirrors the oracle request `provider` object field-for-field. It is the
// caller's routing policy: which vendors, in what order, under what data/price/quant
// constraints. Zero value = OpenRouter defaults (fallbacks on, data collection allowed).
type ProviderPrefs struct {
	Order             []string // vendor slugs, exact try-order; non-empty disables load-balance
	Only              []string // if non-empty, keep ONLY these vendors
	Ignore            []string // drop these vendors
	AllowFallbacks    *bool    // nil == true (oracle default); false stops after the first model that yields ≥1 endpoint
	RequireParameters bool     // keep only endpoints whose SupportedParams ⊇ the request's params
	DataCollection    string   // "allow" (default) | "deny" (drop endpoints that train on prompts)
	ZDR               bool     // true → keep only zero-retention endpoints
	Quantizations     []string // if non-empty, keep only endpoints whose Quantization ∈ this set
	Sort              string   // "" (load-balance) | "price" | "throughput" | "latency"
	MaxPrice          MaxPrice // per-dimension price ceilings (prompt/completion in per-MTok; request/image per-unit)
}

// MaxPrice is the oracle `provider.max_price` object: a ceiling per pricing dimension, each
// optional (nil == no ceiling). Prompt/Completion are compared in per-MILLION-TOKEN units
// (matching the oracle's max_price semantics); Request/Image are compared per-unit (USD per
// request / per image) since those endpoint prices are not token-scaled.
type MaxPrice struct {
	Prompt     *float64
	Completion *float64
	Request    *float64
	Image      *float64
}

// RequestedParams captures which parameters the request uses, for require_parameters. Names
// is a set of OpenAI/OpenRouter parameter names (e.g. "tools", "response_format").
type RequestedParams struct {
	Names map[string]struct{}
}

// RouteResult is the ordered outcome of a routing decision. Candidates[0] is tried first;
// the rest are fallbacks in order. ModelForID is the base (variant-stripped) model id that
// Candidates[0] serves — the served model id outcome D echoes back to the client.
type RouteResult struct {
	Candidates []Endpoint
	ModelForID string
}

// Resolve is the pure routing decision. For each requested model id it desugars any variant
// into preferences, snapshots that id's endpoints, FILTERs by the caller's constraints, SORTs
// per the effective strategy, and appends — model-partition ordered (model[0]'s survivors
// before model[1]'s). If fallbacks are disabled it stops after the first model that yields any
// endpoint. An empty overall result is ErrNoEndpoints (caller → 404).
//
// It is read-locked over the catalog: it takes ONE read lock and reads a consistent snapshot,
// so it never tears against a concurrent hot Register and never mutates catalog state.
func (c *Catalog) Resolve(spec RouteSpec) (RouteResult, error) {
	allowFallbacks := spec.Prefs.AllowFallbacks == nil || *spec.Prefs.AllowFallbacks

	var seed int64
	if spec.Seed != nil {
		seed = *spec.Seed
	} else {
		seed = spec.Now.UnixNano()
	}
	rng := rand.New(rand.NewSource(seed))

	c.mu.RLock()
	defer c.mu.RUnlock()

	var candidates []Endpoint
	for _, requested := range spec.Models {
		baseID, variants := splitVariant(requested)
		prefs := applyVariants(spec.Prefs, variants)

		eps, ok := c.byModel[baseID]
		if !ok || len(eps.list) == 0 {
			continue
		}
		// Snapshot under the lock; filter/sort operate on copies, never the live slice.
		snapshot := append([]Endpoint(nil), eps.list...)

		filtered := filterEndpoints(snapshot, prefs, spec.Params)
		// freerouter-d9d ROUTING SAFETY: GAP-FILL ONLY + CROSS-MODE REFUSAL, applied to THIS
		// model's candidates before sort. Must run on every path (Only/Ignore/etc. must never
		// smuggle a peer-vendor endpoint past these two invariants).
		filtered = restrictFederationCandidates(snapshot, filtered, c.localSettlementMode, c.localSettlementChainID)
		if len(filtered) == 0 {
			continue
		}
		sorted := sortEndpoints(filtered, prefs, rng, spec.Now)
		candidates = append(candidates, sorted...)

		if !allowFallbacks {
			break // this model yielded ≥1 endpoint; fallbacks disabled → stop here.
		}
	}

	// freerouter-d9d ROUTING SAFETY: NEVER-DEARER, applied to the FULL cross-model candidate
	// list (the "next-best option" may be a different model in the fallback chain — gap-fill
	// above already forbids a peer and a local endpoint coexisting for the SAME model).
	candidates = dropDearerFederatedCandidates(candidates)

	if len(candidates) == 0 {
		return RouteResult{}, ErrNoEndpoints
	}
	return RouteResult{Candidates: candidates, ModelForID: candidates[0].Model.ID}, nil
}

// peerVendorPrefix is the federated-peer catalog-entry vendor convention (internal/peer.
// VendorSlug: "peer:<pubkey>"). catalog cannot import internal/peer — internal/peer already
// imports catalog (stager.go), so the reverse would cycle — so the "peer:" prefix is
// duplicated here. Keep in lockstep with internal/peer.VendorSlug if that convention changes;
// peer_test.go / resolve_internal_test.go both assert the literal prefix.
const peerVendorPrefix = "peer:"

// isPeerVendor reports whether an endpoint's vendor slug names a federated peer catalog entry
// rather than an operator-onboarded local vendor.
func isPeerVendor(vendor string) bool {
	return strings.HasPrefix(vendor, peerVendorPrefix)
}

// restrictFederationCandidates enforces two freerouter-d9d routing-safety invariants on ONE
// requested model's candidate list, before sort:
//
//   - GAP-FILL ONLY: if the operator holds this model from ANY non-peer (local) vendor, every
//     peer-vendor endpoint is dropped for this model — federation only ever fills a genuine
//     gap in local coverage; it never undercuts a model the operator already serves itself,
//     even when a peer's ad is cheaper.
//   - CROSS-MODE REFUSAL: a peer-vendor endpoint whose settlement mode+chain does not EXACTLY
//     match this catalog's configured local settlement mode+chain is dropped. This re-checks,
//     independently, what internal/peer.Worker.Admit already enforces at discovery time
//     (before a cross-mode ad ever reaches the descriptor pipeline) — defense in depth: the
//     routing decision must never simply trust that a catalog entry was admitted safely.
//
// snapshot is the RAW (pre-prefs-filter) endpoint set for this model id, used only to decide
// whether the operator holds the model locally — filtering by the caller's OWN preferences
// (Only/Ignore/etc.) must never make a truly-local model look like a gap. filtered is the
// prefs-filtered set the exclusion actually applies to.
func restrictFederationCandidates(snapshot, filtered []Endpoint, localMode, localChain string) []Endpoint {
	hasLocal := false
	for _, e := range snapshot {
		if !isPeerVendor(e.Vendor) {
			hasLocal = true
			break
		}
	}
	out := make([]Endpoint, 0, len(filtered))
	for _, e := range filtered {
		if isPeerVendor(e.Vendor) {
			if hasLocal {
				continue // GAP-FILL ONLY: this model is already held locally
			}
			if e.SettlementMode != localMode || e.SettlementChainID != localChain {
				continue // CROSS-MODE REFUSAL
			}
		}
		out = append(out, e)
	}
	return out
}

// dropDearerFederatedCandidates enforces freerouter-d9d NEVER-DEARER: a federated (peer-
// vendor) candidate priced above the buyer's cheapest available non-peer option ANYWHERE in
// the full resolved candidate list — the buyer's next-best option, their own BYO key / a
// direct provider (docs/design/federation-settlement.md: "never route federated if it is
// dearer than the buyer's next-best option") — is dropped. It runs over the FULL cross-model
// candidate list (not per requested model): after restrictFederationCandidates, a peer and a
// local endpoint can only coexist here when they serve DIFFERENT models in the caller's
// models[] fallback chain (gap-fill-only already forbids them coexisting for the SAME model).
// When no non-peer candidate survives anywhere (a pure gap-fill resolution with no direct
// alternative at all), there is no next-best option to compare against, so every peer
// candidate passes through unchanged — that is exactly the intended gap-fill-with-no-
// alternative case.
func dropDearerFederatedCandidates(candidates []Endpoint) []Endpoint {
	bestNonPeer := math.Inf(1)
	for _, e := range candidates {
		if !isPeerVendor(e.Vendor) {
			if p := effectivePrice(e); p < bestNonPeer {
				bestNonPeer = p
			}
		}
	}
	if math.IsInf(bestNonPeer, 1) {
		return candidates // no direct alternative anywhere: nothing to compare against
	}
	out := make([]Endpoint, 0, len(candidates))
	for _, e := range candidates {
		if isPeerVendor(e.Vendor) && effectivePrice(e) > bestNonPeer {
			continue // NEVER-DEARER: dearer than the buyer's next-best direct option
		}
		out = append(out, e)
	}
	return out
}

// effectivePrice is the per-MTok completion price used to compare a federated candidate's
// cost against the buyer's next-best option — the same metric sortEndpoints' "price" strategy
// ranks by.
func effectivePrice(e Endpoint) float64 {
	return perTokenToPerMTok(e.Price.Completion)
}

// splitVariant separates a requested model id into its base id and any ":variant" suffixes.
// Model ids are "author/slug" (no colon); every colon-separated tail segment is a variant, so
// variants compose ("author/m:nitro:free" → base "author/m", variants ["nitro","free"]).
func splitVariant(requested string) (baseID string, variants []string) {
	baseID = requested
	for {
		i := lastColon(baseID)
		if i < 0 {
			break
		}
		variants = append([]string{baseID[i+1:]}, variants...)
		baseID = baseID[:i]
	}
	return baseID, variants
}

// lastColon returns the index of the last ':' in s, or -1.
func lastColon(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == ':' {
			return i
		}
	}
	return -1
}

// applyVariants desugars each recognized variant into a COPY of prefs (the input is never
// mutated). FULL variants change routing:
//   - "nitro" → Sort = "throughput"
//   - "floor" → Sort = "price"
//   - "free"  → prompt & completion price ceilings of 0 (keeps only zero-price endpoints)
//
// PASSTHROUGH variants are recognized but change nothing yet (behavior lands in a later epic):
//   - "online", "thinking", "extended"
//
// An unrecognized suffix is ignored (not an error): model ids do not contain ':', so it
// degrades to a plain base-id lookup rather than rejecting a possibly-valid future variant.
func applyVariants(base ProviderPrefs, variants []string) ProviderPrefs {
	prefs := base // struct copy; slice/pointer fields are read-only in the filter/sort paths
	for _, v := range variants {
		switch v {
		case "nitro":
			prefs.Sort = "throughput"
		case "floor":
			prefs.Sort = "price"
		case "free":
			zero := 0.0
			// Copy MaxPrice so we never mutate the caller's pointers; set token ceilings to 0.
			mp := prefs.MaxPrice
			mp.Prompt = &zero
			mp.Completion = &zero
			prefs.MaxPrice = mp
		case "online", "thinking", "extended":
			// recognized, passthrough — no routing change yet.
		default:
			// unrecognized variant — ignore.
		}
	}
	return prefs
}

// filterEndpoints keeps an endpoint only if it satisfies EVERY active constraint in prefs.
// It is pure and allocates a fresh slice (never mutates its input).
func filterEndpoints(eps []Endpoint, prefs ProviderPrefs, params RequestedParams) []Endpoint {
	only := toSet(prefs.Only)
	ignore := toSet(prefs.Ignore)
	quant := toSet(prefs.Quantizations)

	out := make([]Endpoint, 0, len(eps))
	for _, e := range eps {
		if len(only) > 0 {
			if _, ok := only[e.Vendor]; !ok {
				continue
			}
		}
		if _, ok := ignore[e.Vendor]; ok {
			continue
		}
		if prefs.RequireParameters && !subset(params.Names, e.SupportedParams) {
			continue
		}
		if prefs.DataCollection == "deny" && e.DataPolicy.TrainsOnPrompts {
			continue
		}
		if prefs.ZDR && e.DataPolicy.Retention != "zero" {
			continue
		}
		if len(quant) > 0 {
			// Quantization is often "" (unknown) from outcome A. Because this branch runs ONLY
			// when the caller specified quantizations, an unknown "" endpoint is EXCLUDED here —
			// the caller asked for a specific quant and we cannot prove this endpoint matches.
			if _, ok := quant[e.Quantization]; !ok {
				continue
			}
		}
		if prefs.MaxPrice.Prompt != nil && perTokenToPerMTok(e.Price.Prompt) > *prefs.MaxPrice.Prompt {
			continue
		}
		if prefs.MaxPrice.Completion != nil && perTokenToPerMTok(e.Price.Completion) > *prefs.MaxPrice.Completion {
			continue
		}
		if prefs.MaxPrice.Request != nil && parseUSD(e.Price.Request) > *prefs.MaxPrice.Request {
			continue
		}
		if prefs.MaxPrice.Image != nil && parseUSD(e.Price.Image) > *prefs.MaxPrice.Image {
			continue
		}
		out = append(out, e)
	}
	return out
}

// OutageWindow is how long the default load-balance avoids an endpoint after its telemetry
// stamped an outage (design §2.2). An endpoint whose LastOutage is within this window of the
// decision clock is skipped by load-balance — UNLESS every candidate is outaged, in which case
// they are all kept (routing must never fail for lack of a "healthy" endpoint).
const OutageWindow = 30 * time.Second

// sortEndpoints orders the survivors per the effective strategy. It is pure: it copies the
// input and returns a new slice. Precedence: explicit Order > Sort key > default load-balance.
// now is the decision clock (spec.Now) — read ONLY by the default load-balance to apply the
// <30s-outage avoidance; the explicit Order/Sort strategies ignore it (a caller that pins an
// order or a sort key gets exactly what it asked for).
func sortEndpoints(eps []Endpoint, prefs ProviderPrefs, rng *rand.Rand, now time.Time) []Endpoint {
	out := append([]Endpoint(nil), eps...)

	// Explicit provider.order: stable sort by index in Order; unlisted vendors fall to the
	// tail. A non-empty Order pins the sequence and disables load-balance entirely.
	if len(prefs.Order) > 0 {
		rank := make(map[string]int, len(prefs.Order))
		for i, v := range prefs.Order {
			if _, seen := rank[v]; !seen {
				rank[v] = i
			}
		}
		tail := len(prefs.Order)
		rankOf := func(vendor string) int {
			if r, ok := rank[vendor]; ok {
				return r
			}
			return tail
		}
		sort.SliceStable(out, func(i, j int) bool {
			return rankOf(out[i].Vendor) < rankOf(out[j].Vendor)
		})
		return out
	}

	switch prefs.Sort {
	case "price":
		sort.SliceStable(out, func(i, j int) bool {
			ci, cj := perTokenToPerMTok(out[i].Price.Completion), perTokenToPerMTok(out[j].Price.Completion)
			if ci != cj {
				return ci < cj
			}
			return perTokenToPerMTok(out[i].Price.Prompt) < perTokenToPerMTok(out[j].Price.Prompt)
		})
		return out
	case "throughput":
		sort.SliceStable(out, func(i, j int) bool {
			return betterThroughput(healthTPS(out[i]), healthTPS(out[j]))
		})
		return out
	case "latency":
		sort.SliceStable(out, func(i, j int) bool {
			return betterLatency(healthLatency(out[i]), healthLatency(out[j]))
		})
		return out
	default:
		return loadBalance(out, rng, now)
	}
}

// isRecentlyOutaged reports whether an endpoint's telemetry stamped an outage within
// OutageWindow of now (design §2.2). Guards keep it conservative: a zero `now` (no clock) or a
// zero LastOutage (never outaged) is never outaged; a negative age (clock skew: now before the
// stamp) is never outaged.
func isRecentlyOutaged(e Endpoint, now time.Time) bool {
	if now.IsZero() || e.LastOutage.IsZero() {
		return false
	}
	age := now.Sub(e.LastOutage)
	return age >= 0 && age < OutageWindow
}

// partitionOutaged splits endpoints into (healthy, outaged) by the <30s-outage window. Order
// within each partition is preserved (registration order). Pure; allocates fresh slices.
func partitionOutaged(eps []Endpoint, now time.Time) (healthy, outaged []Endpoint) {
	for _, e := range eps {
		if isRecentlyOutaged(e, now) {
			outaged = append(outaged, e)
		} else {
			healthy = append(healthy, e)
		}
	}
	return healthy, outaged
}

// loadBalance is the default (no Order, no Sort) strategy: inverse-square price weighting of
// completion price (a $1/M provider is 9× likelier than a $3/M one), with the primary drawn
// from the seeded RNG and the remainder ordered by weight descending. It is stable-first: a
// zero/tie weight preserves registration order.
//
// The <30s-outage avoidance (design §2.2) runs FIRST: endpoints telemetry (epic #3) stamped as
// outaged within OutageWindow of now are SUNK to the tail — never chosen as primary and only
// reached as last-resort fallbacks — so load-balance steers live traffic away from a flapping
// provider without dropping it entirely (resilience is preserved). If EVERY candidate is
// outaged, all are load-balanced normally (routing must never fail for lack of a healthy one).
func loadBalance(eps []Endpoint, rng *rand.Rand, now time.Time) []Endpoint {
	healthy, outaged := partitionOutaged(eps, now)
	if len(healthy) == 0 {
		healthy, outaged = eps, nil // all outaged → balance over everything, never fail
	}
	return append(weightedBalance(healthy, rng), outaged...)
}

// weightedBalance is the inverse-square price-weighted ordering over a candidate set (no outage
// filtering — the caller has already partitioned). Pure given (eps, rng draw).
func weightedBalance(eps []Endpoint, rng *rand.Rand) []Endpoint {
	if len(eps) <= 1 {
		return eps
	}
	weights := make([]float64, len(eps))
	total := 0.0
	for i, e := range eps {
		p := perTokenToPerMTok(e.Price.Completion)
		if p <= 0 {
			// Free/unknown-price endpoint: inverse-square would be +Inf. Clamp to a tiny
			// price so free endpoints get an astronomically-high but FINITE weight (and
			// multiple free endpoints weigh equally), avoiding Inf/NaN in the draw.
			p = 1e-9
		}
		w := 1.0 / (p * p)
		weights[i] = w
		total += w
	}

	// Draw the primary proportional to weight.
	r := rng.Float64() * total
	primary := len(eps) - 1
	acc := 0.0
	for i, w := range weights {
		acc += w
		if r < acc {
			primary = i
			break
		}
	}

	// Order the remainder by weight descending, stable (ties keep registration order).
	rest := make([]int, 0, len(eps)-1)
	for i := range eps {
		if i != primary {
			rest = append(rest, i)
		}
	}
	sort.SliceStable(rest, func(a, b int) bool { return weights[rest[a]] > weights[rest[b]] })

	out := make([]Endpoint, 0, len(eps))
	out = append(out, eps[primary])
	for _, i := range rest {
		out = append(out, eps[i])
	}
	return out
}

// betterThroughput reports whether throughput a should sort before b: higher first, with
// zero/unknown (nil Health) sinking to the tail.
func betterThroughput(a, b float64) bool {
	az, bz := a == 0, b == 0
	if az != bz {
		return !az // a non-zero sorts before a zero
	}
	if az && bz {
		return false
	}
	return a > b
}

// betterLatency reports whether latency a should sort before b: lower first, with
// zero/unknown (nil Health) sinking to the tail.
func betterLatency(a, b float64) bool {
	az, bz := a == 0, b == 0
	if az != bz {
		return !az
	}
	if az && bz {
		return false
	}
	return a < b
}

func healthTPS(e Endpoint) float64 {
	if e.Health.ThroughputTPS == nil {
		return 0
	}
	return *e.Health.ThroughputTPS
}

func healthLatency(e Endpoint) float64 {
	if e.Health.LatencyP50MS == nil {
		return 0
	}
	return *e.Health.LatencyP50MS
}

// subset reports whether every key of want is present in have.
func subset(want, have map[string]struct{}) bool {
	for k := range want {
		if _, ok := have[k]; !ok {
			return false
		}
	}
	return true
}

// toSet builds a lookup set from a slice, skipping empties. Returns nil for an empty input so
// callers can cheaply test len() == 0.
func toSet(vs []string) map[string]struct{} {
	if len(vs) == 0 {
		return nil
	}
	s := make(map[string]struct{}, len(vs))
	for _, v := range vs {
		if v == "" {
			continue
		}
		s[v] = struct{}{}
	}
	return s
}

// parseUSD parses a plain USD-per-unit price string (request/image dimensions), returning 0
// for a blank or malformed value (never an error — routing must not fail on a display typo).
// Unlike perTokenToPerMTok it does NOT scale, because these dimensions are not token-priced.
func parseUSD(s string) float64 {
	if s == "" {
		return 0
	}
	var v float64
	if _, err := fmt.Sscanf(s, "%g", &v); err != nil {
		return 0
	}
	return v
}

// parseProviderPrefs decodes the raw request `provider` JSON object into ProviderPrefs. A nil
// or empty body yields zero-value prefs (OpenRouter defaults). Malformed JSON is an ERROR so
// the caller (outcome D) can map it to a 400 rather than silently dropping the directives.
// Unknown fields are tolerated (forward-compat). It is defined here (catalog) so the resolver
// owns its own parsing; it is deliberately NOT wired into routing.go (that is outcome D).
func parseProviderPrefs(raw []byte) (ProviderPrefs, error) {
	if len(raw) == 0 {
		return ProviderPrefs{}, nil
	}
	var j providerPrefsJSON
	if err := json.Unmarshal(raw, &j); err != nil {
		return ProviderPrefs{}, fmt.Errorf("catalog: malformed provider preferences: %w", err)
	}
	return ProviderPrefs{
		Order:             j.Order,
		Only:              j.Only,
		Ignore:            j.Ignore,
		AllowFallbacks:    j.AllowFallbacks,
		RequireParameters: j.RequireParameters,
		DataCollection:    j.DataCollection,
		ZDR:               j.ZDR,
		Quantizations:     j.Quantizations,
		Sort:              j.Sort,
		MaxPrice: MaxPrice{
			Prompt:     j.MaxPrice.Prompt,
			Completion: j.MaxPrice.Completion,
			Request:    j.MaxPrice.Request,
			Image:      j.MaxPrice.Image,
		},
	}, nil
}

// providerPrefsJSON mirrors the oracle request `provider` object JSON shape (§1.4). It is the
// wire form parseProviderPrefs decodes; field names match the oracle verbatim.
type providerPrefsJSON struct {
	Order             []string     `json:"order"`
	Only              []string     `json:"only"`
	Ignore            []string     `json:"ignore"`
	AllowFallbacks    *bool        `json:"allow_fallbacks"`
	RequireParameters bool         `json:"require_parameters"`
	DataCollection    string       `json:"data_collection"`
	ZDR               bool         `json:"zdr"`
	Quantizations     []string     `json:"quantizations"`
	Sort              string       `json:"sort"`
	MaxPrice          maxPriceJSON `json:"max_price"`
}

// maxPriceJSON mirrors the oracle `provider.max_price` object; each dimension is optional.
type maxPriceJSON struct {
	Prompt     *float64 `json:"prompt"`
	Completion *float64 `json:"completion"`
	Request    *float64 `json:"request"`
	Image      *float64 `json:"image"`
}
