# OpenRouter parity — status (re-measured 2026-08-22)

> Re-scored against `main` + the oracle-capture harness (`internal/parity/`, `test/oracle/openrouter/`).
> Supersedes the 2026-08-21 audit's ~25-30% API / ~20-25% UX. Oracle corpus: 421 real OpenRouter models
> + the documented OpenAPI 3.1 spec + 5 per-model `/endpoints` captures. Full re-assessment lives in the
> conductor transcript; this is the durable summary.

## Bottom line (structural estimate, not volumetric)
| Axis | Audit (08-21) | Now (08-22) |
|---|---|---|
| API — classic OR surface | ~25-30% | **~65-70%** |
| API — vs OR's *full current* surface (Responses/embeddings/enterprise) | ~15% | **~40-45%** |
| UX | ~20-25% | **~55-60%** |

The defining gap (one-model→one-vendor, no preference engine) is CLOSED — freerouter is a real router.

## The verification-honesty axis (the operator's actual bar)
- **Class A — oracle-DERIVED conformance** (schema/expectations from captured OpenRouter fixtures, ratcheted):
  `/models` object (421/421 parse), **routing preferences proven against REAL captured `/endpoints` facets of 5
  real models** (the strongest proof), chat/stream envelope + usage + served-provider metadata, caching/multimodal/
  structured/plugin request shapes, all read-endpoint shapes. These meet the oracle bar.
- **Class B — real behavior vs OUR fakes** (not captured OpenRouter bytes): the routing e2e (real meter, fixture
  prices, fake upstreams), telemetry (synthetic health records), rate-limits/keys/settings/BYOK (own-value tests,
  no oracle counterpart for these mutations).
- **Class C — the CAPTURE GAP (explicit):** NO live `/chat/completions` response body was ever captured
  (needs a spend key; manifest fixture #6 = unverified). So the chat wire is conformed to OpenRouter's
  **documented** contract, not its **observed** bytes. Only 5 `/endpoints` fixtures; public capture returns null
  telemetry. The `livevendor` live cross-check is build-tag-gated, non-CI, and a soft Logf.
- **Verdict:** shape/wire conformance to OpenRouter's PUBLISHED contract is genuinely oracle-derived + ratcheted;
  routing BEHAVIOR is oracle-derived vs real captured provider facets. Anything needing OpenRouter's LIVE runtime
  response is proven only vs our fakes until a keyed capture lands. **That key is the one gate to upgrade the chat
  claims from "conforms to docs" to "conforms to observed OpenRouter" — the operator's exact standard.**

## Done (oracle-verified where noted)
#1 routing (prefs/fallback/variants/auto/served-provider — oracle-derived) · #2 breadth (9 adapters; see wiring gap) ·
#3 telemetry · #4 caching+structured+multimodal+transforms+web-search-seam · #5 read endpoints · #6 discovery UX ·
#7 playground · #8 keys/settings · #9 BYOK · #10 rate-limits · verification harness.

## Remaining (sized; buildable vs reserved)
**Highest yield now (buildable):**
- **Wire the 6 dormant onboarded vendors into the prod gateway cold-start + grow curated model lists** — biggest
  VOLUMETRIC lever. Prod gateway wires only DeepInfra+Bedrock+1 generic today; effective catalog ~tens of models vs
  OpenRouter's 421. The other 6 (together/fireworks/mistral/hyperbolic/novita + generic) are 1 `Register` line each.
- **Durable ProductStore** (`cec`) — settings + key display-names reset on restart (only prefstore.Memory ships;
  metering key/balance/tenant IS durable). Replace with SQLite/Postgres.
- **Quantization routing** (`49e`, in flight) · full recursive JSON-schema validation · streaming strict validation ·
  real auto-router spend-ranking · `/key`+`/generation` usage aggregates (need usage-telemetry) · legacy `/completions`
  + embeddings · OAuth PKCE · data_collection/zdr oracle proof (capture `/providers` policy).

**Reserved (need a live backend / real creds / spend go-live):**
- **Live capture of real chat/completions + more `/endpoints`** — needs an OpenRouter API key (spend). This is the
  single gate that converts the Class-B/C chat claims into true observed-OpenRouter conformance (the operator's bar).
- Live web-search backend (Exa/native — seam ready) · file-parser backend · auto/crypto top-up + payment go-live
  (Baron-gated) · `livevendor` served-provider cross-check (needs the key).

**Post-parity stretch:** #12 enterprise (workspaces/orgs/SSO/SCIM/guardrails) — entirely greenfield, XL, wants operator steer.

## Third measurement (2026-08-22, buildable classic surface EXHAUSTED)
**~80-85% classic API · ~50-55% full-surface API · ~65-70% UX** (harness 29/29 green at assessment).
This cycle drained the buildable classic-surface backlog — 10 items landed (completions+embeddings, OAuth PKCE,
data-policy proof, durable ProductStore, recursive schema, quant routing, 6-vendor prod wiring, presets,
usage-informed auto, streaming strict-detect); 4 are Class-A oracle-derived (embeddings, OAuth PKCE, quantization,
providers regions/ToS). Smaller headline jump than the 2nd measure by design: the 2nd closed the DEFINING gap
(became a real router); this one tapped out the remainder.
**Essentially NO buildable classic-surface item remains.** What's left:
- **Reserved (Baron-gated):** OPENROUTER_API_KEY live-capture (the ONE gate: converts chat from "conforms to docs"
  to "conforms to OBSERVED OpenRouter" — the operator's exact bar; still untouched, zero Class-C closure this cycle) ·
  live web-search + file-parser backends (seams ready) · payment go-live / auto-topup · enterprise #12 (greenfield XL).
- **Buildable but NOT classic surface:** the Responses API (OpenAI's newer stateful surface OR now proxies) — the
  main reason full-surface sits at ~50-55%.
- **Volumetric caveat (the honest weak axis):** prod cold-starts 8 vendors when keyed (DeepInfra+Groq live-slurp +
  Bedrock + together/fireworks/mistral/hyperbolic/novita curated), effective ~35-50 curated models + 2 live-slurp
  vs OpenRouter's 421. Growth mechanism is uniform (one table/curated-model row) but curated lists are deliberately
  small — and can't grow without REAL verified per-model pricing (a peer already refused to fabricate 2026 prices).

## Fourth measurement (2026-08-22 — Responses surface + the breadth ENGINE)
Two structural lands change the *shape* of the remaining gap (headline %s move modestly; the mechanisms matter more):
- **Responses API O1 landed** (freerouter-650): stateless `POST /responses` — types, non-stream create, full ingress
  translation (input/instructions/tools/tool_choice/text.format→chat, multimodal, function_call round-trip), egress
  reshape relaying the meter's SETTLED cost/is_byok verbatim, and `store`/`previous_response_id`/`background`→400
  pre-reserve (matching OpenRouter's stateless surface). Clean seam: `legacy bool`→`responseEncoder` (chat/legacy/
  responses) so all three surfaces share ONE metered loop — 6 invariants green by construction. **O2 streaming in
  flight; O3 tools/reasoning-stream + O4 oracle parity-ratchet queued.** Full-surface API ~50-55% → **~58-62%** (O1;
  reaches ~68-72% when O2-O4 land). Oracle-shaped (openapi.json), Class-A on completion of O4.
- **The volumetric weak axis now has an ENGINE** (freerouter-695 epic): the ~96-97%-zero-code categorization
  (`docs/design/vendor-onboarding-automation.md`) is PROVEN and the machine is built — **`cmd/vendorgen`** assembles
  `adapter.Onboarding` descriptors for OpenRouter's OpenAI-compat majority with REAL pricing lifted verbatim from the
  captured `models.json` (never fabricates; drops priceless models; mirrors the server never-bill-0 gate), and
  **`vendors.registry.json`** makes breadth DATA: +N grounded rows = +N zero-code vendors, no per-vendor code. Seeded
  16 (12 A live-slurp + 4 B static-priced). This does NOT by itself raise the *effective* live catalog (that still
  needs registry rows + live vendor keys at an instance) — but it converts "breadth can't scale for OSS" from an open
  question into a solved mechanism. The remaining breadth work is DATA curation (freerouter-066) + a bounded ~3-adapter
  bespoke tail (freerouter-0b0: Vertex the one new wire; Nova/Claude-on-AWS = regs on existing bedrock).
- **Net:** classic API ~80-85% (unchanged — was already exhausted) · full-surface API **~58-62%** (Responses O1) ·
  UX ~65-70% (unchanged this cycle). The honest frontier is now: finish Responses O2-O4, grow the registry, and the
  Baron-gated live tail (OR-key route permanently CLOSED, so Class-C stays accepted-as-is; payment/prod go-live).

## Fifth measurement (2026-08-22 — Responses surface COMPLETE + oracle-ratcheted)
The full Responses API landed this cycle (O1 foundation → O2 streaming → O3 translation-path tests → O4 oracle
parity ratchet, all merged) and is now **Class-A oracle-derived**:
- **O2 streaming** — the `response.*` SSE event protocol (created/in_progress/output_item/content_part/output_text
  delta+done/completed, function_call_arguments delta+done, reasoning_text delta+done, response.failed) over the SAME
  `streamMetered` loop; commit-point/fallback unchanged; the post-commit-mid-stream-failure invariant proven on the
  Responses surface.
- **O3** — end-to-end tests for every translation path (tool_choice, tools flat→nested, text.format json_schema with
  structured.go strict validation firing, multimodal input_image→image_url with multimodal.go validation, reasoning
  input-skip/egress-item/stream-events) + non-stream Responses fallback invariants. NO code fixes were needed — O1+O2
  had already built every path; the gap was coverage.
- **O4** — `internal/parity/responses_parity_test.go`: the metered POST /responses envelope + streaming events are
  compared against the CAPTURED `openapi.json` components (`OpenResponsesResult`/`OutputMessage`/`OutputItemFunctionCall`/
  `OutputItemReasoning`/`OpenAIResponsesUsage`/`StreamEvents`), ratcheted (fails on Extra, missing, or divergent event
  type); store/previous_response_id/background→400 grounded in the oracle's `store:const-false`; a guard asserts the
  oracle declares NO stateful Responses paths (fails→scope-upgrade signal).
- **One real gap the ratchet surfaced, now being closed** (freerouter-991, in flight): the stateless envelope didn't
  echo the oracle-declared request-config (temperature/top_p/tools/tool_choice/instructions/metadata/parallel_tool_calls/
  presence_penalty/frequency_penalty). Pure config-echo (not statefulness) — being populated in toResponsesResult and
  the ratchet tightened to zero accepted-missing.
- **Net:** classic API ~80-85% · **full-surface API ~68-72%** (Responses now complete + oracle-verified) · UX ~65-70%.
  Remaining buildable: the config-echo close (991, in flight), the bounded ~3-adapter bespoke tail (0b0) + registry
  growth (066). Genuinely Baron-gated: payment/prod go-live, live web-search/file-parser backends, enterprise #12.
  (OR-key route permanently CLOSED — Class-C chat-bytes gap stays accepted-as-is.)
