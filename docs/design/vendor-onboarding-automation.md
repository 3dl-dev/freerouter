# Automated vendor onboarding — the OSS breadth lever (freerouter-695)

> An OSS router can't ask anyone to hand-onboard 400+ vendors. Automate it. Grounded categorization of
> OpenRouter's full public vendor list (from the free committed fixtures) + the descriptor-generation pipeline.

## Headline
Of the ~92 text-chat providers in OpenRouter's public `/providers` (102 real minus ~10 modality-only):
**~89 (≈96-97%) onboard with ZERO new Go** — pure descriptor DATA (categories A+B) or already-done (D).
**Only ~3 need a bespoke code adapter** (AWS Bedrock/Vertex native-wire family), and only **ONE is a genuinely
new wire (Google Vertex)** — Bedrock's Converse wire already exists (Nova/Claude-on-AWS are just model regs on it).
Anthropic/Google-AI-Studio/Cohere now ship OpenAI-compat shims → category B (data), not C (code). That is why the
bespoke tail is ~3, not ~20.

## The structural finding that makes it mechanical
- `test/oracle/openrouter/models.json` (421 models) is keyed by model AUTHOR, not serving-provider, and carries a
  **full `pricing` object for ALL 421 (100%)** + context + supported_params. So: an onboarded model's real LIST
  PRICE + context is DERIVABLE from the fixture — **zero fabrication, no vendor/OR call**.
- For a first-party author (openai/anthropic/mistral/deepseek/xai/cohere/google) → models.json filtered to the
  author = exact model list. For an aggregator (together/fireworks/deepinfra/groq…) → the vendor's live `/models`
  (the generic adapter already slurps it via `openai_list`) gives the LIST; models.json gives price/context by id.

## Categories (102 real providers; fake-provider excluded)
| Cat | Meaning | New Go? | Count | Per-vendor unknowns |
|---|---|---|---|---|
| **A** pure OpenAI-compat (bearer + /chat/completions + /models openai_list) | none | ~62 | base_url, key_env only |
| **B** OpenAI-compat + a quirk (no /models→static, header/query auth, per-tenant base_url, field renames) | none (descriptor) | ~19 | base_url + auth quirk + curated list |
| **C** non-OpenAI wire (Vertex generateContent+GCP auth; Bedrock Converse+SigV4) | bespoke adapter | ~3 (1 truly new wire: Vertex; 2 reuse bedrock/) | full adapter |
| **D** already onboarded | — | 7 | — |
| **E** non-text modality (image/audio/video/embeddings) — out of chat scope | separate surface | ~10 | — |
Model level: 406/421 (96.4%) are text-chat = the generic adapter's scope; all 421 priced.

## Descriptor field sources (the ~8-field descriptor; only 2 are per-vendor)
| field | source | mechanical? |
|---|---|---|
| slug/display_name | providers.json | ✅ |
| **base_url** | per-vendor REGISTRY (or one doc-read) | ⚠️ the main unknown |
| **auth.scheme/header/query** | REGISTRY (default bearer) | ⚠️ B only; A=default |
| auth.key_env | `UPPER(slug)_API_KEY` | ✅ |
| chat path/models path/discovery/streaming | defaults (/chat/completions, /models, openai_list, sse) | ✅ |
| field_map/unsupported_params/finish_reason_map | empty default; B override from registry | ✅ |
| model list | A: live /models at probe · B: models.json filtered to author (id re-prefixed slug/…) | ✅ |
| **pricing + context** | models.json by id (100% coverage) | ✅ fully, no fabrication |
| data_policy (tos/regions) | providers.json | ✅ |

## Pipeline (no Claude for the A/B majority)
`assemble(providerRecord, registryEntry, modelsByAuthor) → adapter.Onboarding` (pure function): defaults + registry
base_url/auth + (B) static model list & pricing from models.json → POST to the DESCRIPTOR-ACCEPT endpoint
(`POST /api/v1/providers/onboard/descriptor`, freerouter-2d6) → existing Validate+Probe+SeamProof gate → hot-register.
Claude reserved ONLY for the residue (a vendor not in the registry: fall back to the existing ClaudeGenerator web_fetch
to fill base_url/auth — at most one bounded call, only for un-registered vendors).

## Build shape (small)
- **`cmd/vendorgen/`** (~250-350 LOC): reads providers.json + models.json + `vendors.registry.json` → assembles
  descriptors → writes to disk for review OR POSTs each to a running instance's descriptor-accept endpoint (reads each
  vendor's key from its key_env for the live probe). An assembler + HTTP client over the existing onboardsvc shapes.
- **`vendors.registry.json`** (data, ~100 rows: slug→{base_url, auth, discovery, quirks}; default row = bearer/
  /chat/completions//models/openai_list/sse so A-rows are near-empty). THE breadth lever as DATA — a PR that adds 30
  rows onboards 30 vendors, zero code. Seed with the ~20 high-confidence A/B vendors; fill the tail incrementally.
- **Bespoke tail (code, bounded ~3):** `internal/adapter/vertex/` (new, Gemini generateContent + GCP auth);
  Nova/Claude-on-AWS = model regs on the EXISTING bedrock/ adapter; optional azure/ shim (api-version query + deployment path).

## Honest caveats
~26 long-tail A's are presumed-clean pending a one-field (base_url/auth) doc-read — the registry-fill step is where
each becomes ground truth. The ~96% headline is robust: it survives even if a dozen presumed-A turn out B (B is still
zero-code); it'd only weaken if many long-tail vendors used non-OpenAI wires, contrary to the market. `azure` is a
real B-hard (may want a shim). Never fabricate pricing — models.json + vendor docs are the real sources.
