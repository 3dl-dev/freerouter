# OpenRouter Oracle — API + UX Reference

> **Purpose.** OpenRouter is freerouter's design **oracle**: we mirror its API and UX surface for
> drop-in compatibility and diverge only where the moat (recursive tenant sub-wallets,
> un-bypassable metering egress via **forge**, agent-driven vendor onboarding, BYO-keys-per-tenant
> custody, hoistable self-host roots) forces it. This is a **factual reference**, not a design doc.
>
> **Provenance / confidence.** Facts are cited inline. OpenRouter's docs are versioned and change
> often; treat field-level detail as *current-as-observed* (research date **2026-08-20**), not
> frozen truth. Re-derive before hardening any contract. Items sourced from third parties (not
> openrouter.ai) or from live-page rendering are flagged **[3P]** / **[live]** and carry lower
> confidence. Endpoints I could not confirm on a first-party page are flagged **[UNVERIFIED]**.

Base URL: `https://openrouter.ai/api/v1/` · Auth: `Authorization: Bearer <OPENROUTER_API_KEY>`
(source: openrouter.ai/docs/api-reference/overview).

---

## 1. API surface

### 1.1 Attribution & auth headers

| Header | Purpose | Required |
|---|---|---|
| `Authorization: Bearer <key>` | API key auth | yes |
| `HTTP-Referer` | Identifies your app for openrouter.ai rankings/leaderboards | optional |
| `X-Title` (aka `X-OpenRouter-Title`) | Sets app title for marketplace visibility | optional |
| `X-OpenRouter-Categories` | Assigns marketplace categories for app attribution | optional |
| `X-OpenRouter-Metadata: enabled` | Surfaces routing metadata block in the response | optional |

Source: openrouter.ai/docs/api-reference/overview, /chat-completion. The `HTTP-Referer`/`X-Title`
pair is the canonical OpenRouter attribution mechanism that drives the public app leaderboard.

### 1.2 `POST /chat/completions`

Path `/chat/completions` · method `POST`. OpenAI Chat Completions-compatible; OpenRouter
"normalizes the schema across models and providers." Source: /docs/api-reference/chat-completion.

**Request — OpenAI-standard fields (MIRROR):**
`messages` (required; roles system/user/developer/assistant/tool), `model`, `stream` (default
false), `temperature` (0–2), `max_tokens`/`max_completion_tokens`, `top_p`, `top_k`, `stop`
(≤4), `frequency_penalty`, `presence_penalty`, `repetition_penalty`, `logit_bias`, `logprobs`,
`seed`, `response_format` (`text`|`json_object`|`json_schema`|`grammar`|`python`), `tools`,
`tool_choice`, `parallel_tool_calls`, `user`.

**Request — OpenRouter-specific fields:**

| Field | Shape / values | Notes |
|---|---|---|
| `models` | `string[]` | Fallback model list (routing) |
| `provider` | object | Provider routing prefs — see §1.4 |
| `plugins` | array | auto-router, web-search, web-fetch, file-parser, etc. |
| `transforms` | `string[]` | Message transforms (e.g. `middle-out` compression) [3P: widely documented; not re-confirmed on first-party page this pass] |
| `reasoning` | `{effort, summary, ...}` | Reasoning-model config |
| `session_id` | string ≤256 | Sticky routing + observability |
| `metadata` | key-value, ≤16 pairs (64-char keys, 512-char values) | |
| `trace` | `{trace_id, span_name, generation_name, ...}` | Observability |
| `prediction` | `{type:"content", content}` | Predicted-outputs speedup |
| `cache_control` | `{type:"ephemeral"}` | Anthropic-style cache directive |
| `debug` | `{echo_upstream_body, ...}` | |

**Response (non-streaming) — `object:"chat.completion"`:** `id`, `object`, `created` (unix),
`model`, `system_fingerprint?`, `service_tier?`, `choices[]`, `usage`.
- `choices[].{index, finish_reason, message{role, content, tool_calls?, reasoning?, refusal?}, logprobs?}`.
- `usage`: `prompt_tokens`, `completion_tokens`, `total_tokens`, `prompt_tokens_details{cached_tokens, cache_write_tokens}`, `completion_tokens_details{reasoning_tokens, audio_tokens}`, **`cost`** (USD), **`is_byok`** (bool), `server_tool_use_details`.
- **OpenRouter metadata block** (only when `X-OpenRouter-Metadata: enabled`): `requested`, `strategy`, `region`, `summary`, `attempt`, `is_byok`, `endpoints`, `pipeline[]`.

Source: /docs/api-reference/chat-completion. Note: OpenRouter's `usage.cost` and `is_byok` are
first-class response fields — these are the seams where forge metering attaches (see §3).

**Streaming (SSE):** `stream:true` → `data: {chunk}` lines; chunk `object:"chat.completion.chunk"`
with `choices[].delta`; terminated by `data: [DONE]`. Usage may appear in the final chunk. MIRROR.

**Errors:** `{error:{code:int, message:string, metadata?:object}}`; HTTP 400/401/**402 (insufficient
credits — also thrown on free models when balance is negative)**/403/429/500/502/503/524. The 402
semantics are where forge's balance check lands.

### 1.3 `GET /models` and the model-id scheme

Path `/api/v1/models` · `GET` (public, unauthenticated). Returns `{data: Model[]}` (edge-cached).
List endpoint also documented with `total_count` + pagination `links.next` and `offset`/`limit`
query params, plus output-modality filters (comma-separated modalities or `all`). Sources:
/docs/guides/overview/models; apis.io OpenRouter Models API [3P].

**Model object (verbatim shape from live `/api/v1/models` [live]):**

```json
{
  "id": "anthropic/claude-opus-5",
  "canonical_slug": "anthropic/claude-opus-5-20260723",
  "hugging_face_id": null,
  "name": "Claude Opus 5",
  "created": 1784912544,
  "description": "…",
  "context_length": 1000000,
  "architecture": {
    "modality": "text+image+file->text",
    "input_modalities": ["text", "image", "file"],
    "output_modalities": ["text"],
    "tokenizer": "Claude",
    "instruct_type": null
  },
  "pricing": {
    "prompt": "0.000005",
    "completion": "0.000025",
    "web_search": "0.01",
    "input_cache_read": "0.0000005",
    "input_cache_write": "0.00000625",
    "input_cache_write_1h": "0.00001"
  },
  "top_provider": { "context_length": 1000000, "max_completion_tokens": 128000, "is_moderated": true },
  "per_request_limits": null,
  "supported_parameters": ["include_reasoning","max_completion_tokens","max_tokens","reasoning",
    "reasoning_effort","response_format","stop","structured_outputs","temperature","tool_choice","tools","verbosity"]
}
```

**Pricing semantics.** Every pricing value is a **string** expressing **USD per unit** (per-token for
`prompt`/`completion`/`input_cache_read`/`input_cache_write*`; per-request for `request`;
per-image for `image`; per-call for `web_search`; per-token for `internal_reasoning`). A pricing
key of `"0"` marks a free/zero-cost dimension. Fields present vary by model (e.g. `request`,
`image`, `internal_reasoning` appear only where relevant). Sources: /docs/guides/overview/models;
live `/api/v1/models`.

**Model-id scheme:** `author/slug` (e.g. `openai/gpt-4o`, `anthropic/claude-3-5-sonnet`).
`canonical_slug` is a permanent, dated slug that never changes; `id` may carry aliases the endpoint
resolves automatically. Source: /docs/guides/overview/models.

**Variant suffixes** (appended to the id, e.g. `anthropic/claude-opus-5:nitro`):

| Suffix | Effect | Source |
|---|---|---|
| `:free` | Route to the $0-cost variant; stricter rate limits, less predictable availability | /docs; datastudios [3P] |
| `:nitro` | Sort providers by **throughput** (tokens/sec) — speed-first | /docs/guides/routing/model-variants/nitro |
| `:floor` | Always pick the **lowest-priced** provider — cost-first | OpenRouter blog: Nitro & Floor shortcuts |
| `:extended` | Larger context window where the provider supports it | datastudios [3P] |
| `:thinking` | Reasoning-oriented behavior enabled | datastudios [3P] |
| `:exacto` | Prefer routes with stronger tool-calling reliability signals | datastudios [3P] |
| `:online` | Adds web search; **legacy** — newer guidance prefers server-side search tools/plugins | datastudios [3P] |

Confidence: `:free`/`:nitro`/`:floor` first-party-confirmed; `:extended`/`:thinking`/`:exacto`/
`:online` from a single 3P explainer — verify against /docs/guides/routing/model-variants/* before use.

### 1.4 Provider routing — the `provider` object

Source: /docs/features/provider-routing.

| Field | Type | Default | Behavior |
|---|---|---|---|
| `order` | `string[]` | — | Provider slugs to try in order |
| `allow_fallbacks` | bool | `true` | Use backup providers when primary unavailable |
| `require_parameters` | bool | `false` | Only providers supporting all request params |
| `data_collection` | `"allow"`\|`"deny"` | `"allow"` | Filter by data-retention policy (`deny` = non-logging only) |
| `zdr` | bool | — | Zero-Data-Retention endpoints only |
| `only` | `string[]` | — | Allowlist of provider slugs |
| `ignore` | `string[]` | — | Blocklist of provider slugs |
| `quantizations` | `string[]` | — | Filter by quant level (int4/int8/fp8/…) |
| `sort` | `"price"`\|`"throughput"`\|`"latency"` (or object) | — | Ordering key |
| `max_price` | `{prompt, completion}` | — | Price ceiling (per-M tokens) |
| `preferred_min_throughput` | number/object | — | Min tok/s, percentile-aware (p50/p75/p90/p99) |
| `preferred_max_latency` | number/object | — | Max latency seconds, percentile-aware |
| `enforce_distillable_text` | bool | — | Only models permitting text distillation |

Default strategy: load-balance across providers prioritizing price, avoiding providers with an
outage in the last 30s; higher-cost providers become fallbacks. Base provider slugs (e.g.
`google-vertex`) match all regions/variants; specific variants need full slugs (`google-vertex/us-east5`).

### 1.5 Model routing (request-level)

`models: string[]` provides an ordered fallback list. **Auto Router**: `model:"openrouter/auto"`
(or `openrouter/auto-beta`) classifies the prompt into ~30 task types, ranks models by aggregate
7-day real-world spend, applies a `cost_tier` (`low`|`medium`|`high`|`xhigh`|`max`), and picks with
fallbacks; `session_id` keeps a conversation on one model. Plugin knobs `allowed_models`
(wildcards like `anthropic/*`) and `excluded_models` constrain it. Source: /docs/features/model-routing.
(Note: a legacy `route:"fallback"` top-level field is referenced in older 3P material but was **not**
confirmed on the current first-party page — **[UNVERIFIED]**.)

### 1.6 Generation stats — `GET /generation?id=`

`GET /generation` · query `id` (required). Returns `{data:{…}}`:

| Field | Type | |
|---|---|---|
| `id`, `model`, `provider_name` | string / string\|null | |
| `tokens_prompt`, `tokens_completion` | int\|null | normalized token counts |
| `native_tokens_prompt`, `native_tokens_completion` | int\|null | provider-reported |
| `total_cost`, `usage` | number | USD |
| `latency`, `generation_time` | number\|null (ms) | |
| `finish_reason` | string\|null | |
| `cache_discount` | number\|null | |
| `created_at` | ISO 8601 | |
| `upstream_id` | string\|null | |
| `cancelled`, `streamed` | bool\|null | |

Source: /docs/api-reference/get-a-generation. This is OpenRouter's per-request usage/cost lookup —
the analogue of a forge ledger entry read.

### 1.7 Credits / limits / key endpoints

| Endpoint | Method | Key fields | Source |
|---|---|---|---|
| `/key` | GET | `label`, `limit`, `limit_reset`, `limit_remaining`, `usage`, `usage_daily/weekly/monthly`, `is_free_tier`, `include_byok_in_limit` | /docs/api-reference/limits |
| `/credits` | GET | `total_credits` (double), `total_usage` (double) | /docs/api-reference/get-credits |
| `/keys` | GET | list keys; `offset` pagination | /docs/features/provisioning-api-keys |
| `/keys/` | POST | create — req: `name`, `limit?`, `limit_reset?`(daily/weekly/monthly/null), `include_byok_in_limit?` | same |
| `/keys/{keyHash}` | PATCH | update — `name`, `limit`, `disabled`, … | same |
| `/keys/{keyHash}` | DELETE | remove key | same |

Key object response: `hash`, `label` (masked `sk-or-v1-abc...123`), `disabled`, `limit`,
`limit_remaining`, `usage` + daily/weekly/monthly, `byok_usage` (+ periods), `created_at`,
`updated_at`. `/credits` is the wallet-balance read; the `/keys` provisioning API is how a parent
account mints scoped, spend-capped sub-keys — the closest OpenRouter primitive to a tenant sub-wallet.

---

## 2. UX surface (marketplace screens)

Sources: /docs/guides/overview/models, /discover, live model page (anthropic/claude-opus-5),
/docs/features/privacy-and-logging, and 3P guides (datastudios, sidsaladi) [3P] where noted.

### 2.1 Model catalog (`/models`, `/discover`)
- **Shows:** every model (551+) with prompt & completion price normalized to **USD/M tokens**,
  context length, modality, tokenizer family, supported parameters, knowledge cutoff, link to the
  canonical model page.
- **Filters:** free-text search; provider/author (OpenAI, Anthropic, …); modality (e.g.
  `text+image->text`); min context length; max prompt/completion price. **Sort:** newest, lowest
  price, longest context.
- **Actions:** open model page, jump to Chat/Playground.

### 2.2 Model detail page (`/<author>/<slug>`) [live]
- **Overview/description** of the model.
- **Providers table** — columns: provider (name+icon), input/output price per-M, cache-read price,
  latency (P50), throughput (tok/s), uptime %. Highlights best throughput/latency and availability.
- **Benchmarks** — e.g. GPQA Diamond, TAU-Bench, with per-provider percentile ranks.
- **Apps** — top ~5 apps by token volume sending traffic to the model (drives the leaderboard fed
  by `HTTP-Referer`/`X-Title`).
- **Metadata** — context window, max output, release date, supported inputs.
- **Actions:** **Compare**, **Playground / Try this model**, API snippet.

### 2.3 Chat / Playground (`/chat`)
- Interactive chat with a model picker; **multi-model compare** (send one prompt to several models
  side by side). Backed by the same `/chat/completions` API. [3P: sidsaladi, datastudios]

### 2.4 Activity / usage dashboard (`/activity`)
- Historic usage; **filter by model, provider, API key**. Per-request rows: model, cost, timing,
  token counts. Spend broken down per model. **Prompts/responses are not stored** (metadata only);
  in org context the feed shows every member's usage metadata. Source: OpenRouter blog (team spend
  controls), FAQ [3P].

### 2.5 Credits / wallet (`/credits`)
- Shows balance; **manual top-up** and **automatic top-up**; **Payment History** opens the Stripe
  dashboard (invoices, billing info). Source: 3P guides + payment-issues KB.

### 2.6 API keys (`/keys`)
- Create / edit / disable / delete keys; set a **credit limit** and **limit_reset** (daily/weekly/
  monthly) per key; **BYOK / provider integrations** — attach your own upstream provider keys.
  Backed by the `/keys` provisioning API (§1.7).

### 2.7 Provider / routing & privacy settings (account Settings)
- **Training opt-out toggle** — allow/deny routing to providers that may train on your data;
  **separate controls for paid vs free** models.
- **Data-policy filter** — restrict (per-request or account-wide) to providers meeting a chosen
  data-retention policy; a provider table surfaces retention duration / zero-retention, train-on-
  prompts yes/no, and ToS links. OpenRouter does **not** auto-route by policy — the user selects.
- **Enterprise:** EU / US in-region processing.
- Source: /docs/features/privacy-and-logging.

---

## 3. Mirror / Moat-diverge / Skip tags

**MIRROR** = copy verbatim for drop-in compat. **MOAT-DIVERGE** = freerouter changes it for a moat
reason. **SKIP** = OpenRouter-specific, not needed.

### API areas

| Area | Tag | If diverge: how |
|---|---|---|
| `POST /chat/completions` request schema (OpenAI + `models`/`provider`/`transforms`/`reasoning`) | **MIRROR** | Drop-in clients depend on it exactly |
| Attribution headers `HTTP-Referer` / `X-Title` | **MIRROR** | Keep for app-leaderboard parity |
| SSE streaming (`data:` chunks, `[DONE]`) | **MIRROR** | Byte-compatible required |
| `usage.cost` + `usage.is_byok` in response | **MOAT-DIVERGE** | Cost/units come from **forge** metering, not computed by freerouter; egress passes through forge so the number is authoritative, not an estimate |
| `402 insufficient credits` semantics | **MOAT-DIVERGE** | Balance check is against the **forge** sub-wallet of the requesting (possibly nested) tenant, not a single root wallet |
| `GET /models` schema + `author/slug` ids + variant suffixes | **MIRROR** | Catalog compat; adapter onboarding emits this shape (§4) |
| Per-model `pricing` object (USD-string per unit) | **MIRROR** shape / **MOAT-DIVERGE** source | Same JSON, but values are operator-set spread over forge's metered unit cost and can differ per tenant / BYOK |
| `provider` routing object (order/only/ignore/sort/max_price/data_collection/zdr) | **MIRROR** | Keep field-for-field; routing engine is freerouter's core |
| Auto Router (`openrouter/auto`, `cost_tier`) | **MIRROR** (later) | Compat-optional; not needed for v1 |
| `GET /generation?id=` usage lookup | **MOAT-DIVERGE** | Backed by a **forge** ledger read, not an OpenRouter-owned usage store; freerouter never stands up its own usage table |
| `GET /credits`, `GET /key` | **MOAT-DIVERGE** | Balance/usage proxied from the tenant's forge sub-wallet; `is_free_tier`/limits map onto the nested-tenant tree, not one account |
| `/keys` provisioning API (create/limit/limit_reset/disable) | **MOAT-DIVERGE** | Generalizes into **recursive tenant sub-wallets** — a key is a metered node in forge's infinitely-nested tree, and minting one can recurse (customer→their customer) |
| `include_byok_in_limit` / `byok_usage` | **MOAT-DIVERGE** | BYO-keys-per-tenant custody is first-class: leaf tenant can hold its own provider creds (zero custody) vs operator-held root keys (operator takes spread) |
| Data-policy fields (`data_collection`, `zdr`) | **MIRROR** | Keep the knobs; provider registry supplies the policy metadata |
| Plugins (web-search/web-fetch/file-parser), `trace`, `session_id`, `metadata` | **MIRROR** (best-effort) | Compat surface; degrade gracefully if unsupported |

### UX screens

| Screen | Tag | If diverge: how |
|---|---|---|
| Model catalog (filters/sort/price-per-M) | **MIRROR** | Same IA; catalog is fed by onboarded adapters (§4) |
| Model detail (providers table, benchmarks, apps) | **MIRROR** | Keep layout; "providers" may include operator-held vs BYOK endpoints |
| Chat / Playground (multi-model compare) | **MIRROR** | Product parity |
| Activity / usage dashboard | **MOAT-DIVERGE** | Data comes from **forge**; must render **per-tenant, nested** — a parent sees rolled-up sub-tenant spend down the tree |
| Credits / wallet + Stripe top-up | **MOAT-DIVERGE** | Wallet is a forge sub-wallet; top-up path is operator-configurable (Polar/whitelabel per mallcop-pro), and each nested tenant has its own; **Stripe-specific flow = SKIP** |
| API keys page (+ BYOK provider keys) | **MOAT-DIVERGE** | Keys map to tenant nodes; BYOK-per-tenant custody UI; sub-key minting can recurse |
| Provider/privacy settings (train opt-out, data policy) | **MIRROR** | Keep knobs; policy metadata from provider registry |
| App-attribution leaderboard / public rankings | **SKIP** | OpenRouter-network-specific; not core to a self-hosted root |
| OpenRouter-hosted marketing/discover ranking pages | **SKIP** | Network-effect surface tied to OpenRouter's single instance; **hoistable** roots each have their own catalog |

---

## 4. Onboarding target schema (provider adapter)

Inferred from `/models` (§1.3), the per-provider endpoint row on the model page (§2.2), and the
`provider` routing object (§1.4). This is the minimal normalized shape freerouter's **agent-driven
onboarding** must emit for a new inference vendor to appear in the catalog and be routable. It is a
**catalog/adapter** schema — it holds **no** metering, ledger, or tenant fields (those are forge's).

```jsonc
{
  "provider": {
    "slug": "acme",                       // routing id; matches provider.order/only/ignore
    "display_name": "Acme Inference",
    "icon_url": "…",
    "base_url": "https://api.acme.ai/v1",  // OpenAI-compatible root
    "auth": {
      "scheme": "bearer",                  // bearer | header | query
      "credential_source": "operator|byok",// operator-held root key vs BYO-per-tenant
      "header_name": "Authorization",      // when scheme=header
      "key_env": "ACME_API_KEY"            // reference, never the secret itself
    },
    "openai_compat": {
      "chat_completions_path": "/chat/completions",
      "models_path": "/models",            // if vendor exposes discovery
      "streaming": "sse",                  // sse | none
      "supports": ["tools","tool_choice","response_format","reasoning","logprobs"],
      "field_map": {                       // where vendor deviates from OpenAI/OpenRouter
        "max_tokens": "max_output_tokens"  // rename/transform rules
      },
      "unsupported_params": ["top_k"],     // drop or reject
      "finish_reason_map": {"end_turn":"stop"}
    },
    "data_policy": {                       // feeds provider.data_collection / :zdr filtering
      "retention": "zero|N-days",
      "trains_on_prompts": false,
      "tos_url": "…",
      "regions": ["us","eu"]
    }
  },
  "models": [
    {
      "id": "acme/acme-large",             // author/slug — becomes catalog id
      "canonical_slug": "acme/acme-large-20260801",
      "name": "Acme Large",
      "context_length": 200000,
      "architecture": {
        "input_modalities": ["text","image"],
        "output_modalities": ["text"],
        "tokenizer": "Acme",
        "instruct_type": null
      },
      "pricing": {                          // USD strings per unit, per §1.3 semantics
        "prompt": "0.000002",
        "completion": "0.000008",
        "input_cache_read": "0.0000002",    // optional dims only where they apply
        "request": "0", "image": "0", "web_search": "0", "internal_reasoning": "0"
      },
      "top_provider": { "context_length": 200000, "max_completion_tokens": 32000, "is_moderated": false },
      "supported_parameters": ["max_tokens","temperature","top_p","tools","tool_choice","response_format","stop"],
      "per_request_limits": null
    }
  ],
  "endpoint_health": {                      // powers the model-page providers table (§2.2)
    "throughput_tps": null, "latency_p50_ms": null, "uptime_pct": null  // measured, not declared
  }
}
```

**Required minimum for routability:** `provider.slug`, `provider.base_url`, `provider.auth.scheme`,
`openai_compat.chat_completions_path`, `openai_compat.streaming`, and ≥1 `models[]` entry with
`id`, `context_length`, and a `pricing.prompt`/`pricing.completion` pair. Everything else enriches
the catalog/model-detail UX. **Metering note:** `pricing` here is the *operator's list price* the
catalog displays; the *billed* unit cost flows through forge at egress — the adapter declares price,
forge enforces the wallet. Health fields are **measured** by freerouter, not vendor-declared.

---

## 5. Known gaps & uncertainties

- **`/models` per-model schema field list** is first-party-documented (/docs/guides/overview/models)
  and corroborated by a live `/api/v1/models` fetch; exact `pricing` keys present **vary per model**.
  Treat the key set as open, values as USD strings.
- **Variant suffixes** `:extended`/`:thinking`/`:exacto`/`:online` rest on a single 3P explainer;
  only `:free`/`:nitro`/`:floor` are first-party-confirmed this pass. Verify at
  /docs/guides/routing/model-variants/* before relying on semantics.
- **`transforms`** (e.g. `middle-out`) and legacy **`route:"fallback"`** are widely documented in 3P
  material but were not re-confirmed on a first-party page this pass — **[UNVERIFIED]**.
- **UX detail** for Activity/Credits/Keys/Playground is partly 3P (datastudios, sidsaladi,
  OpenRouter blog/KB) plus one live model-page render; screen layouts drift — re-check against the
  live site before pixel-matching.
- `X-OpenRouter-Metadata`, `plugins`, `trace`, `prediction`, `cache_control`, `debug` request fields
  come from the chat-completion reference; some are recent/beta and may change shape.
- Not researched this pass (out of scope but adjacent): `/completions` (legacy text), embeddings,
  images, the Coinbase/crypto top-up path, and the full plugin catalog.
