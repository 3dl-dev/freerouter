// Package catalog is freerouter's read-only routing + pricing index over the registered
// provider adapters (internal/adapter). It answers the two questions the metered router
// asks per request: which provider serves this model id, and what is this model's price —
// the latter as a metering.PriceSource the linked meter uses to compute the AUTHORITATIVE
// billed cost.
//
// As of the routing-engine multi-endpoint refactor (OpenRouter-parity epic #1, outcome A),
// the index is model id → a SET of endpoints, not one vendor. Two vendors serving the same
// model id now COEXIST (both endpoints), which is what a real marketplace resolver
// (outcome B: provider prefs) and fallback (outcome D) later select among. Behavior is
// unchanged this outcome: Route() still returns the FIRST endpoint, so the metered egress
// path (internal/core/routing.go) is byte-for-byte identical until the resolver lands.
//
// BOUNDARY (the catalog never meters): the prices here are the operator's LIST PRICE, the
// display metadata each adapter declares (oracle §1.3, contract CONTRACT-CRED-3). The
// catalog only shape-translates that list price into the per-MTok form the linked meter
// consumes; it computes, debits, sums, and stores nothing. It holds no tenant, wallet,
// balance, or usage state — it is read-only routing config loaded at cold start
// (contract CONTRACT-SLESS-3). "Real pricing" (freerouter-ffa DoD) means: the adapter's
// declared list price — not a test literal — is the number the meter settles against,
// wired through PriceSource. An Endpoint carries LIST PRICE only; it meters nothing.
package catalog

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog/health"
)

// Endpoint is ONE routable way to serve a model id: a specific vendor's provider, the model
// as that vendor normalized it, and the facets a resolver (outcome B) filters/ranks on. It
// is the atom the multi-endpoint index holds; a model id maps to one or more of these.
//
// BOUNDARY: Price is the operator's declared LIST PRICE (display/estimate metadata) only —
// the endpoint meters nothing. Health is MEASURED telemetry (oracle §2.2) and stays
// zero/nil until endpoint telemetry (epic #3) fills it; an adapter never declares it.
type Endpoint struct {
	Key             string              // stable endpoint id: Vendor + "|" + Model.ID
	Vendor          string              // descriptor Slug — the credential vendor at egress
	Provider        adapter.Provider    // the adapter that serves this endpoint
	Model           adapter.Model       // the model as this vendor normalized it
	Price           adapter.Pricing     // LIST PRICE only (display/estimate metadata)
	ContextLength   int                 // derived from Model.ContextLength
	SupportedParams map[string]struct{} // set built from Model.SupportedParameters
	Quantization    string              // per-endpoint quant level, lifted from adapter.Model.Quantization; "" == unknown (resolver's quantizations filter, freerouter-49e)
	EgressModelID   string              // vendor-native model id POSTed at the wire (lifted from adapter.Model.Egress; defaults to Model.ID when the adapter leaves it empty). The router substitutes this into the outbound request so the vendor receives its own id, not the catalog id (freerouter-45f).
	DataPolicy      adapter.DataPolicy  // from the provider descriptor (feeds data_collection/:zdr filtering)
	Health          adapter.EndpointHealth
	// LastOutage is when endpoint telemetry (epic #3) last stamped a run of failures as an
	// outage; the zero time means "never outaged". Populated by RefreshHealth from the health
	// store, it drives the default load-balance's <30s-outage avoidance (resolve.go §2.2). Like
	// Health it is MEASURED observability, never adapter-declared, and it is left zero until a
	// refresh runs.
	LastOutage time.Time
	// SettlementMode/SettlementChainID are lifted verbatim from the provider descriptor's
	// declared settlement fields (freerouter-d9d routing safety, CROSS-MODE REFUSAL) — "" for
	// an ordinary local vendor, a federated peer's advertised rail for a "peer:<pubkey>"
	// vendor. Read ONLY by the resolver (resolve.go); never a metering/billing value.
	SettlementMode    string
	SettlementChainID string
}

// buildEndpoint derives one Endpoint's facets from a provider descriptor, the provider, and
// one of its normalized models. It is PURE: no I/O, no locking — model discovery already ran
// before the catalog lock is taken. Health is left zero (epic #3 measures it); Quantization is
// lifted from the model the adapter DECLARED it on (adapter.Model.Quantization) — "" when the
// vendor exposes no quant, which the resolver treats as unknown (freerouter-49e closed the gap).
func buildEndpoint(desc adapter.ProviderDescriptor, p adapter.Provider, m adapter.Model) Endpoint {
	params := make(map[string]struct{}, len(m.SupportedParameters))
	for _, sp := range m.SupportedParameters {
		params[sp] = struct{}{}
	}
	// Egress id: the vendor-native wire id when the adapter declared one, else the catalog id
	// (the common case where the vendor's own id IS the catalog id). This is what the router
	// POSTs as "model" — decoupled from Model.ID, which stays the oracle author/slug the meter
	// prices/settles against (freerouter-45f).
	egressID := m.Egress
	if egressID == "" {
		egressID = m.ID
	}
	return Endpoint{
		Key:               desc.Slug + "|" + m.ID,
		Vendor:            desc.Slug,
		Provider:          p,
		Model:             m,
		Price:             m.Pricing,
		ContextLength:     m.ContextLength,
		SupportedParams:   params,
		Quantization:      m.Quantization, // vendor-declared per-endpoint quant (oracle PublicEndpoint.quantization)
		EgressModelID:     egressID,
		DataPolicy:        desc.DataPolicy,
		SettlementMode:    desc.SettlementMode,
		SettlementChainID: desc.SettlementChainID,
	}
}

// endpoints holds every registered endpoint for one model id, plus the canonical model row
// shown in GET /models. canonical is the FIRST-registered model for the id (stable display
// identity); list is the append-ordered set of routable endpoints (Route returns list[0]).
type endpoints struct {
	canonical adapter.Model // first-registered model for the id — the row shown in Models()
	list      []Endpoint    // all endpoints serving the id, in registration order
}

// Catalog is the registered set of providers and the model→endpoints / model→price index
// built from their normalized catalogs. It is built at cold start and read on every routed
// request. It also supports POST-BOOT hot registration: a runtime-onboarded vendor is
// Register()ed into the LIVE catalog so it is Route()-able in the SAME process, with no
// restart (freerouter-9b6, the "self-serve" claim). The mutex makes that concurrent
// register/route safe — writers (Register) take the write lock; readers (Route, Endpoints,
// Models, PriceSource) take the read lock. Registration is still infrequent relative to
// routing, so an RWMutex keeps the read path effectively uncontended.
type Catalog struct {
	mu      sync.RWMutex
	byModel map[string]*endpoints
	order   []string // model ids in first-registration order — drives Models() ordering

	// localSettlementMode/localSettlementChainID are THIS instance's configured federation
	// settlement rail (freerouter-d9d CROSS-MODE REFUSAL; docs/design/
	// federation-settlement.md invariant (5)). The zero value ("") means no settlement mode
	// is configured — the resolver then fails CLOSED, refusing every peer-vendor candidate
	// (an unconfigured instance can prove compatibility with nothing), rather than silently
	// treating "unconfigured" as "compatible with any mode."
	localSettlementMode    string
	localSettlementChainID string
}

// New returns an empty catalog. Register providers into it before serving.
func New() *Catalog {
	return &Catalog{byModel: make(map[string]*endpoints)}
}

// SetLocalSettlement configures this instance's federation settlement mode+chain — the value
// CROSS-MODE REFUSAL (resolve.go, freerouter-d9d) compares every peer-vendor candidate's
// advertised settlement mode+chain against. Typically called once at boot from operator
// config; safe to call at any time (write-locked, like Register).
func (c *Catalog) SetLocalSettlement(mode, chainID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.localSettlementMode = mode
	c.localSettlementChainID = chainID
}

// Register discovers a provider's normalized catalog (adapter.Models) and APPENDS an endpoint
// per model to that model id's endpoint set, associating it with the provider and its vendor
// slug (used as the credential vendor at egress). Two DIFFERENT vendors registering the same
// model id now COEXIST as two endpoints. Re-registering the same Endpoint.Key (same
// vendor|modelID) REPLACES that endpoint in place, so a hot re-onboard UPDATES rather than
// duplicates. The FIRST registration of a model id sets its canonical display row.
//
// Safe to call after boot on the live catalog (the runtime hot-register path): it takes the
// write lock, so a concurrent Route sees either the pre- or post-register state, never a torn
// map. Model discovery (p.Models) runs BEFORE the lock is taken, so a slow openai_list HTTP
// discovery never blocks in-flight routing.
func (c *Catalog) Register(ctx context.Context, p adapter.Provider) error {
	desc := p.Descriptor()
	models, err := p.Models(ctx)
	if err != nil {
		return fmt.Errorf("catalog: discover %q models: %w", desc.Slug, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range models {
		ep := buildEndpoint(desc, p, m)
		eps, ok := c.byModel[m.ID]
		if !ok {
			// First registration of this model id: it becomes the canonical display row.
			c.byModel[m.ID] = &endpoints{canonical: m, list: []Endpoint{ep}}
			c.order = append(c.order, m.ID)
			continue
		}
		// Idempotent replace-in-place on the same vendor|modelID; otherwise append (coexist).
		replaced := false
		for i := range eps.list {
			if eps.list[i].Key == ep.Key {
				eps.list[i] = ep
				replaced = true
				break
			}
		}
		if !replaced {
			eps.list = append(eps.list, ep)
		}
	}
	return nil
}

// Route resolves a request model id to the provider that serves it, the vendor slug to
// resolve a credential under, and the normalized model. It returns the FIRST endpoint in the
// id's list (back-compat: single-route behavior preserved so internal/core/routing.go is
// unaffected this outcome — the resolver that honors provider prefs is outcome B). ok is
// false for an unknown model. It takes the read lock so it is safe against a concurrent hot
// Register.
func (c *Catalog) Route(modelID string) (provider adapter.Provider, vendor string, model adapter.Model, ok bool) {
	c.mu.RLock()
	eps, found := c.byModel[modelID]
	var ep Endpoint
	if found && len(eps.list) > 0 {
		ep = eps.list[0]
	} else {
		found = false
	}
	c.mu.RUnlock()
	if !found {
		return nil, "", adapter.Model{}, false
	}
	return ep.Provider, ep.Vendor, ep.Model, true
}

// Endpoints returns ALL endpoints registered for a model id, in registration order, or
// ok=false for an unknown model. It is the accessor a later resolver (outcome B) and fallback
// (outcome D) consume to select among coexisting vendors. It returns a defensive COPY taken
// under the read lock: the underlying slice grows/updates on hot Register, so a shared header
// would race an in-flight reader. (The copied Endpoints share the Provider/Model values,
// which are read-only after registration.)
func (c *Catalog) Endpoints(modelID string) ([]Endpoint, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	eps, ok := c.byModel[modelID]
	if !ok || len(eps.list) == 0 {
		return nil, false
	}
	return append([]Endpoint(nil), eps.list...), true
}

// ModelEndpoints returns the canonical display model row AND all endpoints for a model id
// (registration order), or ok=false for an unknown model. It is the read the per-model
// endpoints surface (GET /models/:author/:slug/endpoints, parity epic #5) consumes: the
// canonical row supplies the model envelope (id/name/created/description/architecture), the
// endpoints supply the per-provider rows. Defensive COPY of the slice under the read lock,
// same rationale as Endpoints/Models (the underlying slice grows on hot Register).
func (c *Catalog) ModelEndpoints(modelID string) (adapter.Model, []Endpoint, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	eps, ok := c.byModel[modelID]
	if !ok || len(eps.list) == 0 {
		return adapter.Model{}, nil, false
	}
	return eps.canonical, append([]Endpoint(nil), eps.list...), true
}

// HealthSource is the read side of the per-endpoint metrics store (internal/catalog/health):
// given an Endpoint.Key it returns that endpoint's current rolling health snapshot. The
// catalog depends only on this narrow read interface, never on the store's write path — and
// *health.Store satisfies it.
type HealthSource interface {
	Snapshot(key string) (health.Snapshot, bool)
}

// RefreshHealth folds the current measured health of every registered endpoint from the
// metrics store INTO the catalog's stored endpoints (Endpoint.Health + Endpoint.LastOutage),
// under the write lock. This is the seam that makes the pure resolver's throughput/latency
// sort and its <30s-outage load-balance avoidance REAL without the resolver ever reading a
// live store: Resolve keeps reading only its endpoint snapshot, which a prior RefreshHealth
// populated (routing-engine purity preserved). It is a periodic, best-effort SYNC — a missing
// snapshot for an endpoint leaves its prior Health untouched; a nil source is a no-op. Health
// is observability, so bounded staleness between refreshes is acceptable (it never affects
// billing). Safe against a concurrent Register (both take the write lock) and hot re-onboard.
func (c *Catalog) RefreshHealth(src HealthSource) {
	if src == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, eps := range c.byModel {
		for i := range eps.list {
			snap, ok := src.Snapshot(eps.list[i].Key)
			if !ok {
				continue
			}
			eps.list[i].Health = adapter.EndpointHealth{
				ThroughputTPS: snap.ThroughputTPS,
				LatencyP50MS:  snap.LatencyP50MS,
				UptimePct:     snap.UptimePct,
			}
			eps.list[i].LastOutage = snap.LastOutage
		}
	}
}

// Providers returns the DISTINCT provider descriptors across every registered endpoint
// (deduped by vendor Slug, in first-seen order over the model-registration order) — the
// data the provider-directory surface (GET /providers, parity epic #5) shapes to the
// oracle. Read-only: it derives from the registered adapters' descriptors; it holds no
// tenant, wallet, or usage state.
func (c *Catalog) Providers() []adapter.ProviderDescriptor {
	c.mu.RLock()
	defer c.mu.RUnlock()
	seen := make(map[string]bool)
	out := make([]adapter.ProviderDescriptor, 0)
	for _, id := range c.order {
		for _, ep := range c.byModel[id].list {
			if seen[ep.Vendor] {
				continue
			}
			seen[ep.Vendor] = true
			out = append(out, ep.Provider.Descriptor())
		}
	}
	return out
}

// ModelCountsByVendor returns, per vendor slug, the number of DISTINCT model ids that vendor
// serves an endpoint for. It is the honest source for the provider directory's per-vendor model
// count (GET /providers), which CANNOT be derived from the model-id author prefix — a model id is
// namespaced by its AUTHOR (meta-llama, amazon, …), never by the serving vendor (deepinfra,
// bedrock), so the two never join. This counts the actual endpoint index instead. Read-only.
func (c *Catalog) ModelCountsByVendor() map[string]int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	counts := make(map[string]int)
	for _, id := range c.order {
		for _, ep := range c.byModel[id].list {
			// One endpoint per (vendor, modelID) — the register path dedups on Key — so each
			// endpoint in a model's list is a distinct model for its vendor.
			counts[ep.Vendor]++
		}
	}
	return counts
}

// Models returns the aggregate normalized catalog (oracle GET /models data[]) — exactly one
// row per model id (the canonical, first-registered model), in first-registration order.
// Coexisting vendor endpoints for the same id collapse to that single row here; the per-
// endpoint providers table is Endpoints()' job. It returns a defensive COPY taken under the
// read lock: the underlying index grows on hot Register, so a shared header would race an
// in-flight reader.
func (c *Catalog) Models() []adapter.Model {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]adapter.Model, 0, len(c.order))
	for _, id := range c.order {
		out = append(out, c.byModel[id].canonical)
	}
	return out
}

// PriceSource returns a metering.PriceSource backed by the catalog's declared list prices,
// converted to per-MTok rates. This is the wiring that makes settled cost REAL: the linked
// meter, configured with this source, computes each completion's authoritative cost from the
// adapter's own declared price rather than a hardcoded test rate.
//
// It is ENDPOINT-QUALIFIED (routing-engine outcome C): one entry PER ENDPOINT, keyed on
// Endpoint.Key (vendor|modelID), so the SAME model id served by two vendors at two list
// prices settles at each endpoint's OWN price when the meter looks up by the served endpoint.
// It ALSO registers the canonical (first-registered) endpoint's price under the bare model id,
// which the meter's composite-key FALLBACK resolves — this is what the pre-call estimate (no
// served vendor yet) and any single-endpoint / back-compat lookup hit. This is pure
// display-metadata shape translation; no charge is computed.
func (c *Catalog) PriceSource() PriceSource {
	c.mu.RLock()
	defer c.mu.RUnlock()
	prices := make(map[string]metering.Price, len(c.byModel))
	for id, eps := range c.byModel {
		// Canonical bare-model-id key: the composite-key fallback target (estimate,
		// single-endpoint, back-compat).
		prices[id] = ListPriceToMeterPrice(eps.canonical.Pricing)
		// Per-endpoint composite keys: the actually-served endpoint's own price.
		for _, ep := range eps.list {
			prices[ep.Key] = ListPriceToMeterPrice(ep.Price)
		}
	}
	return PriceSource{prices: prices}
}

// PriceSource implements metering.PriceSource over a static snapshot of the catalog's
// list prices. It is read-only after construction.
type PriceSource struct {
	prices map[string]metering.Price
}

// Price resolves an opaque pricing key (a composite Endpoint.Key, or a bare model id
// for the fallback path) to its per-MTok rates, or ok=false if the key is unknown.
func (p PriceSource) Price(key string) (metering.Price, bool) {
	pr, ok := p.prices[key]
	return pr, ok
}

// Compile-time proof the catalog price source satisfies the linked meter's PriceSource.
var _ metering.PriceSource = PriceSource{}

// ListPriceToMeterPrice converts an adapter's declared LIST PRICE (oracle §1.3: USD PER
// TOKEN as decimal strings, per-dimension) into the linked meter's per-MILLION-TOKEN rate
// form. An empty or unparseable dimension contributes 0 (a free/absent dimension). This
// is pure shape translation of display metadata — no charge is computed here.
func ListPriceToMeterPrice(p adapter.Pricing) metering.Price {
	return metering.Price{
		InputPerMTok:      perTokenToPerMTok(p.Prompt),
		OutputPerMTok:     perTokenToPerMTok(p.Completion),
		CacheReadPerMTok:  perTokenToPerMTok(p.InputCacheRead),
		CacheWritePerMTok: perTokenToPerMTok(p.InputCacheWrite),
	}
}

// perTokenToPerMTok parses a USD-per-token string and scales it to USD-per-million-tokens.
// A blank or malformed value is treated as zero (free/absent), never an error — the
// catalog must not fail routing on a display-metadata typo.
func perTokenToPerMTok(usdPerToken string) float64 {
	if usdPerToken == "" {
		return 0
	}
	v, err := strconv.ParseFloat(usdPerToken, 64)
	if err != nil {
		return 0
	}
	return v * 1_000_000
}
