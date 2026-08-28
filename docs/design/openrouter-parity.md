# OpenRouter parity — the map (freerouter-eae)

> Mandate (2026-08-22): the done-bar is **100% OpenRouter parity, API + UX, proven e2e by driving
> freerouter as an ACTUAL USER against CAPTURED OpenRouter behavior** (the oracle) — not our own
> hand-written expected values. Grounded audit vs openrouter.ai live docs + llms.txt, code-cited to
> `main`. This is the near-term map; freerouter's own deltas (nested resale, hoistable roots, self-serve
> onboarding, two-sided payouts) are the point of the project but show as blank space against the oracle.

## Bottom line (structural-capability estimate, not traffic-weighted)
- **API: ~25-30%** of OpenRouter's classic surface (drop-in chat/completions + streaming + read endpoints
  are real; the ROUTER, caching, multimodal handling, transforms, web-search, keys-provisioning, rate
  limits are absent). Against OR's *full current* surface (Responses API, embeddings, server tools,
  enterprise) → ~15%.
- **UX: ~20-25%.** Marketplace/metering loop is real + e2e-tested; discovery depth (rankings, provider
  comparison, charts), playground depth, keys, settings, integrations, presets are missing/placeholder.
- The ~75% gap is BREADTH (routing intelligence, catalog size, discovery/settings UX), not a broken core.

## The single defining gap
`Catalog.Route(modelID)` is one-model→one-vendor, last-registered-wins (`internal/catalog/catalog.go:81`).
There is NO provider-preference engine, NO `models[]` fallback, NO auto-router, NO `:nitro/:floor/:online`
variants, NO price/latency/throughput sort. `provider`/`models[]` are parsed and forwarded but NOT honored
as routing directives. Without this, freerouter is an OpenAI-compatible **proxy with billing**, not a router.

## Verification methodology (the mandate's teeth) — freerouter-4fe
Every parity claim must be proven against CAPTURED oracle behavior, driven as a real user:
1. **Capture the oracle:** snapshot OpenRouter's real surface as golden fixtures — public `/models` (hundreds
   of models w/ full metadata), documented request/response schemas, model/provider pages. Deep API-response
   capture (chat/routing) needs a real OpenRouter key (spend) — build ALL public capture first; flag the key
   only when genuinely the last gate, never as a stop.
2. **Compare as a user:** drive freerouter (real API calls + browser) and assert it reproduces the captured
   oracle shape/behavior. Replace hand-written expected values with oracle-derived truth. Our current 15 e2e
   specs assert OUR values — re-anchor them to the oracle where the oracle is capturable.
3. Parity for a capability is "done" only when its oracle-capture comparison passes e2e.

## Build epics (sized; sequence below)
| # | Epic | Size | Depends | Core scope |
|---|---|---|---|---|
| 1 | **Routing engine** | XL | catalog→multi-endpoint refactor | provider prefs (order/only/ignore/sort/data_collection/require_parameters/quant/max_price/zdr); `models[]` fallback + `route:fallback`; `openrouter/auto`; `:nitro/:floor/:online/:free` variants |
| 2 | Model/provider breadth | L (ongoing) | onboarding pipeline (exists) | onboard 20-40 real vendors via the onboard-vendor skill; mechanism built, catalog empty |
| 3 | Endpoint telemetry | L | #1 + metrics store | measure latency/throughput/uptime per endpoint (EndpointHealth is a stubbed schema); powers sort/tables/rankings |
| 4 | Request-feature completeness | L | per-adapter capability map | first-class prompt caching + cache accounting; structured-output strict validation; multimodal image/PDF; transforms (middle-out); web-search plugin |
| 5 | Missing read endpoints | M | — | `/models/:a/:s/endpoints`, `/providers`, `/key`, richer `/generation` fields, grouped `/activity`; maybe `/completions`, embeddings |
| 6 | Web UX — discovery | L | #2,#3 | rich catalog filters; provider-comparison model pages + charts; rankings/leaderboards; provider directory |
| 7 | Web UX — playground | M | — | multi-turn, system prompt, param controls, multi-model compare, attachments, web-search toggle |
| 8 | Keys & settings | M | key-provisioning API | key CRUD page + `/keys` API; settings (privacy/data-policy, provider prefs); presets |
| 9 | **BYOK surface** | S-M | resolver (exists) | endpoint + Integrations page to register per-tenant BYO keys — resolver already walks the tree; cheapest high-value win |
| 10 | Rate limiting | M | reinstate RPM/TPM (was dropped) | per-key RPM/TPM, 429, `X-RateLimit-*` — policy call: intentionally removed from the meter |
| 11 | Auto/crypto top-up + OAuth PKCE | M | payment go-live (reserved) | auto top-up, crypto, `/auth/keys` OAuth |
| 12 | Enterprise (post-parity stretch) | XL | all | workspaces/orgs/SSO/SCIM/guardrails/observability |

## Sequence (highest parity-yield-per-effort first, defining epic in parallel)
- **Wave 0 (now):** `4fe` verification harness foundation (oracle capture of public /models + schema compare) ·
  `#1` routing-engine DESIGN pass (XL — design before build).
- **Wave 1:** `#1` routing-engine build · `#9` BYOK surface · `#5` missing read endpoints.
- **Wave 2:** `#4` request-feature completeness · `#7` playground depth · `#2` breadth (onboard real vendors).
- **Wave 3:** `#3` telemetry · `#6` discovery UX · `#8` keys/settings · `#10` rate limits.
- **Later/reserved-tail:** `#11` (payment go-live) · `#12` enterprise.

## Re-verify before locking (oracle pass flagged these unverified)
- `X-Title` vs `X-OpenRouter-Title` attribution header name.
- Whether OpenRouter's embeddings endpoint / Responses API are GA (affects baseline parity scope).
- Several OR API-ref URLs 404'd (docs reorg); `/completions`, model-endpoints, `/keys`, `/activity`, coinbase
  paths are from llms.txt + historical knowledge → marked unverified; confirm during #5.
