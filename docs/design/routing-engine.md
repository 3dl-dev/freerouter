# Routing engine — design (parity epic #1, freerouter-b1e)

> The defining OpenRouter-parity gap. Today `Catalog.Route(modelID)` is one-model→one-vendor,
> last-registered-wins; `provider`/`models[]` are parsed but NOT honored. This turns freerouter into
> a real router: one model id → N provider endpoints, picked per-request by caller preferences with
> transparent fallback. Wire shapes MIRROR the oracle; the only divergence is that selection is our
> engine and settled price flows through the `frmeter` seam (never computed in the router).

## Load-bearing decision (CONDUCTOR-APPROVED): endpoint-qualified pricing
The meter prices by model id alone (`catalog.PriceSource.Price(modelID)`, `metering.PriceSource`). Multi-
endpoint means the SAME model id has different prices per endpoint (DeepInfra vs Bedrock serving llama-3.1
at different `pricing.prompt`). To settle the ACTUAL served endpoint's price (a hard parity requirement —
`usage.cost` is the real served cost), the price key becomes **`vendor|modelID`**. `frmeter.Usage` already
carries `ModelID`+`Vendor`, so no new seam field — only `metering.PriceSource.Price`'s lookup contract keys
on the composite. Stays generic (no freerouter vocabulary) → extraction-clean invariant preserved. This is
the one `metering/` change; everything else is additive within `internal/`.

## 1. Catalog refactor — multi-endpoint index
- `byModel map[string]entry` → `byModel map[string]*endpoints`; each `Endpoint{Key(vendor|modelID), Vendor,
  Provider adapter.Provider, Model, Price, ContextLength, SupportedParams set, Quantization, DataPolicy,
  Health(nil until epic #3)}`. `endpoints{canonical adapter.Model, list []Endpoint}`.
- `Register` APPENDS (idempotent by `Endpoint.Key` — re-onboard replaces in place, preserving hot-register +
  RWMutex discipline). **`adapter.Provider` interface UNCHANGED** — breadth (epic #2) just registers more
  adapters; where two serve the same id they coexist as endpoints. `Models()` shows one row per id (first
  registered = canonical display).
- New `Resolve(RouteSpec) (RouteResult, error)` — pure, read-locked, no I/O. `Route(modelID)` kept as a
  back-compat shim (Resolve with defaults, first candidate) until routing.go cuts over.
- `PriceSource()` re-keyed on `Endpoint.Key`.

## 2. Resolver (pure, exhaustively testable)
`RouteSpec{Models []string (primary first), Prefs ProviderPrefs, Params RequestedParams, Now}`.
`ProviderPrefs` mirrors the oracle `provider` object: `Order, Only, Ignore, AllowFallbacks(*bool default
true), RequireParameters, DataCollection(allow|deny), ZDR, Quantizations, Sort(""|price|throughput|latency),
MaxPrice{prompt,completion,request,image}`. Parsed from raw `req.Provider` via `parseProviderPrefs` (malformed
→ 400, not silent drop).
Algorithm: for each model id (split `:variant`, desugar to prefs): endpointsFor(baseID) → FILTER (only/ignore/
require_parameters/data_collection/zdr/quantizations/max_price) → SORT → append (model-partition order:
model[0]'s endpoints before model[1]'s). Empty → 404.
- SORT: `Order` non-empty → stable sort by index in Order (others to tail; disables load-balance). Else by
  `Sort`: price(asc)/throughput(desc, Health)/latency(asc, Health). Else **default load-balance**: drop
  providers with a &lt;30s outage (Health hook; all stable until epic #3), then **inverse-square price weighting**
  (a $1/M provider 9× likelier than $3/M) via a SEEDABLE RNG (deterministic under test; assert distribution).

## 3. Fallback execution + un-bypassable metering
**One reservation, sized to the worst-case candidate, settled against the winner.** Reserve once (covers the
most expensive candidate; meter delta-settles down to actual); iterate candidates reusing the SAME `res`;
`Settle` on first success against the served endpoint's vendor+model; `Release` if all fail. Rationale: keeps
the 402/budget check atomic; avoids a concurrent-request race that per-attempt Reserve/Release would open.
- `Credential(tenant, ep.Vendor)` moves INSIDE the loop (per-endpoint); a missing cred is fallbackable (not a
  hard 402) when fallbacks allowed.
- `openEgress` stays the ONLY egress door; fallback iterates constructions of `meteredEgress`, each still
  requiring the opaque `res` — type-system un-bypassability untouched.
- **shouldFallback:** yes on conn-error/timeout(zero bytes), 429, 5xx, unsupported-param(if require off),
  401/403(operator misconfig — try next, log), context-exceeded. **NO** on our-meter-402(depleted — surface
  immediately, never masked), client-400, `allow_fallbacks:false`(surface first error).
- **Stream cutoff:** cannot fall back mid-stream. Track `wroteContent`; fail BEFORE first flush
  (`errStreamNotStarted`, zero content) → fallbackable; AFTER first flush → committed (settle on reported
  tokens or release if none, close `[DONE]`, NO fallback).
- **Invariants (test bar):** exactly one settle == one endpoint's cost (no double-charge) · exhaustion leaves
  wallet at pre-request balance (full release, no leak) · settled `vendor|modelID` == served endpoint
  (`/generation.provider_name` matches) · reservation opacity preserved.

## 4. Variants + auto + models[]
- `:nitro`→Sort=throughput · `:floor`→Sort=price · `:free`→filter to zero-price endpoints (+stricter limits,
  epic #10) — FULL. `:online`/`:thinking`/`:extended` — recognized passthrough (behavior in epic #4), logged.
  Variants compose (`:nitro:free`).
- `models[]`: `RouteSpec.Models = [req.Model] ++ req.Models`; model-partition fallback. `route:"fallback"` =
  alias ensuring allow_fallbacks. 
- `openrouter/auto`: USAGE-INFORMED deterministic heuristic (freerouter-87a). Filter chat-capable endpoints
  supporting the requested params, then rank by a RECENT-USAGE POPULARITY signal DESC, tie-broken by price ASC,
  then registration order; cap N; degrade to a default set if the catalog is empty; echo the real served model.
  The signal is per-model recent request COUNT, derived read-only from the meter's recorded usage over the
  requesting tenant's most-recent up-to-200 generations (behind the `Meter.Usage` read seam — never metering/
  internals; auto expansion runs in request-prep BEFORE reserve, so the six metering invariants are untouched).
  COLD START (fresh deployment / no recorded usage / read error) → all scores 0 → the ranking degenerates
  EXACTLY to the prior cheapest-first price heuristic, so auto still works before any usage accrues. Endpoint-
  level health (throughput/uptime, epic #3) is applied DOWNSTREAM by the resolver's endpoint sort, not here —
  auto keeps to model SELECTION. It is honestly a heuristic, NOT OpenRouter's exact global 7-day-spend model
  (that + prompt-classification/cost-tier remain deferred); it is genuinely usage-informed rather than price-only.

## 5. Response fidelity
Add `Provider string` to `meteredChatResponse` + stream terminal chunk = the winning `ep.Vendor` (mirrors
OpenRouter's served-provider indicator). Real `usage.cost`/`is_byok` become correct automatically once
endpoint-qualified pricing + served-vendor Settle land. `/generation.provider_name` reflects the chosen
endpoint (no handler change — Settle records the served vendor).

## 6. Verification vs the oracle (via freerouter-4fe harness)
- **Layer 1 (no key):** capture `GET /models/:author/:slug/endpoints` (which providers serve model X, at what
  price/context/quant/policy) as fixtures; assert `Resolve` produces the ordering the oracle's documented
  rules imply for each pref (`:floor`/sort:price → cheapest-first; only/ignore/quant/max_price/data_collection/
  zdr → filtered set; order → exact sequence). This is the BULK of coverage, key-free.
- **Layer 2 (needs OpenRouter key — spend):** for a few requests with `X-OpenRouter-Metadata: enabled`,
  capture OR's actual strategy/attempt/served-provider and assert freerouter selects the same over an
  equivalent endpoint set. `livevendor`-gated; build all of layer 1 first — the key is never a stop.
- Re-anchor routing e2e specs to oracle-derived truth (cheaper vendor in `response.provider` + its price in `usage.cost`).

## 7. Ordered build outcomes (each a testable rd item; fakes-only unless noted)
- **A — Multi-endpoint catalog + registration.** byModel→`map[string]*endpoints`; Register appends (idempotent
  by Key); Endpoint + pure buildEndpoint; Route shim; Models/PriceSource still work. Test: 2 providers/same id
  → 2 endpoints; hot-register race-free (-race); Models one row per id.
- **B — The resolver (pure).** Resolve + parseProviderPrefs + FILTER + SORT (incl. seeded default load-balance).
  Test: table-driven per filter/sort matches expected ordering; distribution within tolerance; empty → 404.
- **C — Endpoint-qualified pricing + seam settle.** PriceSource keyed on Endpoint.Key; `metering.PriceSource`
  keys on vendor|modelID; Settle uses served endpoint. Test: two endpoints/one model settle at own price;
  metering import-lint still clean.
- **D — Fallback execution + metering correctness.** routeMetered iterates on one reservation; per-endpoint
  Credential; shouldFallback; §3 invariants; stream cutoff (errStreamNotStarted). Test: scripted fake failures
  (429/500/conn/mid-stream); exactly-one-settle/full-release; no double-charge; 402 never masked; -race.
- **E — Variants + auto + models[].** :nitro/:floor/:free full + :online/:thinking/:extended passthrough;
  models[] partition fallback; minimal openrouter/auto + degrade. Test: each variant desugars+reorders fixture;
  models[] crosses models; auto picks + echoes served model.
- **F — Response-provider fidelity.** `provider` on response + stream terminal; /generation reflects served
  endpoint. Test: response.provider == served vendor (stream+non-stream); usage.cost == served price.
- **G — Oracle-capture routing verification.** Layer 1 resolver-conformance vs captured /endpoints fixtures
  (no key) + re-anchor routing e2e; scaffold livevendor-gated layer 2 (needs key).
Lanes: A → (B ∥ C) → D → E → F → G. G-layer1 can start once B lands.
