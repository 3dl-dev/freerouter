# freerouter — oracle-capture parity harness

> Foundation for the OpenRouter-parity done-bar (`docs/design/openrouter-parity.md`,
> "Verification methodology"). freerouter proves parity by driving itself as a real user and
> comparing against **OpenRouter's own CAPTURED behavior** — the oracle — **not** against
> hand-written expected values. This doc is how the machine works and how a later lane adds a
> new captured-surface comparison.

## The one rule

**The captured fixture IS the truth.** The comparison loads a golden fixture captured from
OpenRouter and derives the oracle schema from it at test time. No test hand-encodes
OpenRouter's schema as Go expected-values — that is the anti-pattern the mandate forbids. A
re-capture (an oracle change) flows straight into the comparison with no code edit.

## Two pieces

### 1. Capture — `cmd/oraclecapture`

Fetches OpenRouter's **public** (keyless) surface and writes versioned golden fixtures under
`test/oracle/openrouter/` (committed):

| Fixture | Source | What it is |
|---|---|---|
| `models.json` | `GET https://openrouter.ai/api/v1/models` | The full public model catalog — hundreds of real model objects with the rich metadata (`architecture`, `pricing`, `top_provider`, …). The ground truth for `/models` object-shape parity and a corpus to prove freerouter can parse. |
| `openapi.json` | `GET https://openrouter.ai/openapi.json` | OpenRouter's documented **OpenAPI 3.1** spec — the authoritative declared contract (component schemas + `required[]`) for the model object and the chat/completions request/response/stream envelopes. |
| `endpoints/<author>__<slug>.json` | `GET https://openrouter.ai/api/v1/models/:author/:slug/endpoints` | The per-provider **endpoints** oracle for a handful of representative **multi-provider** models (llama / deepseek / qwen / mistral): for each provider serving the model, its name + `tag` (the unique routing key), `pricing`, `context_length`, `quantization`, `supported_parameters`, and uptime/throughput. The ground truth for **routing-engine** conformance (epic #1 outcome G) — the resolver's ordering/filtering is proven against these real facets. |
| `providers.json` | `GET https://openrouter.ai/api/v1/providers` | The public **provider directory**: per provider, `name`/`slug`, `privacy_policy_url`/`terms_of_service_url`/`status_page_url`, and `headquarters`/`datacenters` (country codes) — the data-**region** + policy-URL dimensions OpenRouter publishes. Ground truth for the **data-policy routing** verification (`data_collection`/`zdr`). It does **not** carry structured retention/trains-on-prompts/ZDR flags (recorded `unverified`; see the data-policy gap note below). |
| `manifest.json` | (generated) | Per-fixture record: source URL, captured-at, sha256, byte size, and a `status` of `verified` (fetched) or `unverified` (could not be sourced — never fabricated). |

Re-capture on demand:

```bash
make oracle-capture      # or: go run ./cmd/oraclecapture
```

- Needs outbound HTTPS to `openrouter.ai`. On a blocked network the tool prints a clear
  message, exits non-zero, and **leaves the committed fixtures intact** as the fallback
  snapshot — the harness stays runnable.
- The fixtures are **public OpenRouter data** (no key, no secret). They are excluded from the
  `oss-clean` gate (they legitimately carry third-party vendor/doc hostnames + example
  emails); see the `test/oracle/**` entries in `scripts/oss-clean.sh`.

**Not yet captured (documented, not hidden):** DEEP capture of real `POST /chat/completions`
**response bodies** (actual routing/streaming behavior) needs a **real OpenRouter API key
(spend)** — a LATER increment, recorded as an `unverified` manifest entry. Its documented
request/response **schema** is already captured via `openapi.json`, which is what the chat
wire-shape comparison runs against today.

### 2. Compare — `internal/parity`

A normal (compiled, importable) package: fixture loading + schema derivation + a comparison
engine as regular `.go`, the assertions as `_test.go`.

| File | Role |
|---|---|
| `oracle.go` | Locate + load `models.json` / `openapi.json` / `manifest.json`. |
| `schema.go` | Derive an oracle `Schema` (field → allowed JSON types + required) from an OpenAPI component (`$ref`/`type`/`enum`/`oneOf` resolution), then **enrich** allowed types with the live-observed corpus so real-world variance (nullable fields, etc.) is honored. |
| `compare.go` | `Compare(subject, emittedObject, schema) Report` — classifies every emitted field as **match / extra (divergent name) / type-mismatch**, and every oracle-required field as **missing**. |
| `harness_test.go` | `assertRatchet` — the pass/fail policy (below). |
| `models_parity_test.go` | Drives freerouter `GET /models` and compares the model object + nested `architecture`/`pricing`/`top_provider`. |
| `chat_parity_test.go` | Drives real metered chat round-trips (non-stream + stream) and compares the `ChatResult` / `ChatStreamChunk` envelopes + nested choice/message/delta/usage, plus the SSE `data:`/`[DONE]` framing. |
| `fixtures_test.go` | Manifest sanity + proves freerouter's `adapter.Model` parses **every** captured oracle model (drop-in-consume direction). |
| `routing_parity_test.go` | **Routing-engine conformance** (epic #1 outcome G, Layer 1, NO key). Table-driven over every captured `endpoints/` fixture: builds a freerouter `Catalog` whose endpoints carry the model's REAL captured facets (vendor=`tag`, price, context, supported_parameters), then asserts `Resolve` reproduces the ordering/set each provider-preference implies — **expected orderings derived programmatically from the fixture**, never hand-written. |
| `providers_policy_parity_test.go` | **Data-policy routing conformance** (`data_collection`/`zdr`, freerouter-8e31). Captures `/providers`, sources its region + ToS URL into the catalog `DataPolicy` (asserted oracle-equal), anchors the deny/zdr knobs to the oracle `ProviderPreferences` schema, and proves the filter over the real onboarded vendors' declared policy — with a ratchet on the retention/training values OpenRouter does not yet publish. |
| `routing_e2e_parity_test.go` | **Re-anchored routing e2e.** Drives the real metered handler with `provider:{sort:"price"}` over a TWO-endpoint catalog whose vendors + prices come from a captured fixture (cheapest vs dearest real provider), and asserts the cheaper vendor served (via `/generation.provider_name` + settled `usage.cost`). |
| `routing_livevendor_test.go` | **Layer 2 (`//go:build livevendor`, the ONE key-gated piece).** See below. |

### Routing-engine conformance — what is proven vs the captured endpoints (Layer 1, no key)

For each captured multi-provider model, `Resolve` is asserted against expectations **derived from
the fixture data**:

| Preference | Oracle-derived expectation |
|---|---|
| `sort:price` / `:floor` | endpoints ordered cheapest-completion-first == the fixture sorted by price |
| `order:[…]` | the exact requested captured-vendor sequence (unlisted → tail) |
| `only` / `ignore` | the filtered captured-vendor set |
| `require_parameters` | the set whose captured `supported_parameters` ⊇ the request's params |
| `max_price.completion` | the set under a ceiling taken from a real captured price |
| `models[]` partition | primary model's endpoints (price-sorted) before the fallback model's |

**Two documented gaps (this captured surface, honestly not asserted rather than fabricated):**

- **`quantizations`** — the oracle carries per-endpoint `quantization`, but freerouter's onboarding
  schema (`adapter.Model`) has no quant field and `catalog.buildEndpoint` leaves
  `Endpoint.Quantization` empty, so quant-based routing is **not yet wireable end-to-end**. The test
  `quantizations_gap_locked` **ratchets** this: it asserts the registered endpoints carry empty quant
  today, so the day a lane wires quant the test fails and forces a real oracle-derived assertion (the
  quant data is already captured and ready). Tracked routing divergence.
- **`data_collection:deny` / `zdr`** — the public `/endpoints` surface carries **no per-endpoint data
  policy**, so these are proven from the **`/providers`** surface instead (`providers.json`), in
  `providers_policy_parity_test.go`. **Honest finding:** OpenRouter's public `/providers` publishes
  only the data-**region** (`headquarters`/`datacenters`) and the policy-doc URLs per provider — **not**
  structured retention/trains-on-prompts/ZDR flags (those live in the linked policy docs / OpenRouter's
  internal dataset, no public JSON API). So the harness (a) **sources** the region + ToS URL into the
  catalog `DataPolicy` and asserts them oracle-equal, (b) asserts freerouter's deny/zdr **knobs** match
  the oracle's documented `ProviderPreferences` schema, (c) proves the **filter** over the real onboarded
  vendors' declared `DataPolicy` (expected survivor sets derived from it), and (d) records the missing
  retention/training **values** as `unverified` in the manifest — never fabricated — with a **ratchet**
  that fails the moment OpenRouter exposes them. The pure filter mechanics remain covered white-box in
  `internal/catalog`.

Run it:

```bash
make parity              # or: go test -v ./internal/parity/...
```

## The pass/fail policy (`assertRatchet`) — green today, red on regression

Two kinds of assertion, so the suite stays green **without hiding any divergence**:

1. **Hard invariants (never allowlisted).** freerouter must emit **no divergent field names**
   (`Extra == 0`) and **no divergent types** (`TypeMismatch == 0`), so a drop-in OpenRouter
   client parses freerouter's response. A failure here is always a real bug.

2. **Missing-required ratchet.** The oracle-required fields freerouter currently omits are
   compared against a **documented, code-visible baseline** of accepted gaps (each a tracked
   parity-lane TODO). The test fails if:
   - freerouter drops a required field **not** in the baseline (a regression), or
   - freerouter starts emitting a baselined field (parity **progress** — tighten the baseline
     so the gain can never silently regress).

   This is a ratchet, not a weakening: it locks in current parity and forces the gap count to
   only shrink. The baseline is visible in the test with a rationale + the owning lane; it is
   never a silent pass.

Every run logs the **full field-by-field report** (`Report.String()`) so a human sees the
exact parity picture whether it passes or fails.

## Results at foundation (2026-08-22 capture)

freerouter's field **names and types are 100% oracle-faithful** — zero divergent names, zero
type mismatches, on every surface. The moat fields `usage.cost` / `usage.is_byok` are
**documented oracle `ChatUsage` fields**, so they are matches, not divergences. All nested
envelopes (`architecture`, `pricing`, `top_provider`, choice, message, delta, usage) are fully
conformant. freerouter's `adapter.Model` parses all captured oracle models.

The only gaps are **missing oracle-required fields** (tracked baselines, for breadth lanes —
openrouter-parity epics #5/#6):

| Surface | Missing oracle-required | Note |
|---|---|---|
| `/models` model object | `default_parameters`, `links`, `supported_voices` | `links` needs the model-endpoints read route (epic #5); `default_parameters` needs per-model defaults; `supported_voices` needs audio metadata. |
| `POST /chat/completions` response | `system_fingerprint` | OpenAI-standard nullable string — a small, clearly-right fix candidate for a parity lane (add a nullable `system_fingerprint` to the metered response envelope). |
| streaming chunk / choice / message / delta / usage | (none) | fully conformant. |

These were **logged, not fixed**, in the foundation lane: adding them touches the shared
`adapter.Model` / core response types (triggering the architecture-change cascade) and, for
`links` / `default_parameters`, needs real per-model semantics that are a breadth lane's job.
The harness's role is to **prove the gap exists and lock it against regression**, which it does.

## How a later lane adds a new captured-surface comparison

Minimal ceremony — this is the pattern every future parity capability extends:

1. **Capture** the surface: add a `fixtureSpec` (public) or a keyed fetch (deep) to
   `cmd/oraclecapture/main.go`, re-run `make oracle-capture`, commit the fixture + manifest.
   If it needs a key/spend, add it as an `unverified` manifest entry until the key lane lands.
2. **Derive** the oracle schema from the fixture: `openapi.ObjectSchema("<Component>")`
   (`.EnrichTypes(liveCorpus)` if you also captured live objects). Never hand-write it.
3. **Drive** freerouter as a user (reuse `internal/metertest` + `core.NewHandler`, as the chat
   test does) and decode its real response generically (`map[string]any`).
4. **Compare + ratchet:** `parity.Compare(subject, emitted, schema)` then
   `assertRatchet(t, report, acceptedMissing)`. Add a documented baseline only for genuine,
   tracked gaps.
5. Parity for that capability is "done" only when its oracle-capture comparison passes with an
   **empty** baseline.

## The one key-gated piece — Layer 2 routing probe (`livevendor`)

Everything above runs with **no OpenRouter key**. The single exception is
`routing_livevendor_test.go` (`//go:build livevendor`): it additionally checks freerouter's
resolver against OpenRouter's **live served-provider** decision, which needs a real
`OPENROUTER_API_KEY` (spend). It **always compiles** and **skips cleanly** when the key is unset,
so it never gates CI (a keyed/flaky third-party dependency must never gate the default suite —
CLAUDE.md rule 8, same policy as the per-adapter `*_live_test.go` probes).

Armed, it reads OpenRouter's **live** per-model endpoints, sends a real `sort:price` chat and
captures which provider OpenRouter served, then builds a freerouter catalog from those **same live
endpoints** and asserts `Resolve(sort:price)` picks the cheapest — comparing to OpenRouter's served
provider (a hard assertion on freerouter's deterministic cheapest pick; a soft/logged signal on the
live-availability-sensitive OpenRouter choice). Run it explicitly:

```bash
OPENROUTER_API_KEY=... go test -tags livevendor -run Live ./internal/parity/...
```
