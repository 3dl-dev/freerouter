# Onboarding Bedrock + DeepInfra (freerouter-4cde)

> Operator decision (2026-08-21): stop paying Claude at runtime to generate provider
> descriptors as the breadth mechanism. Onboard the two providers we already have creds
> for — AWS Bedrock and DeepInfra — and slurp their catalogs now. OpenRouter stays the
> oracle for FUTURE breadth. This doc is the grounded plan (design agent, both repos read).

## Load-bearing facts

- **Adapter contract** (`internal/adapter/adapter.go`): `adapter.Provider` = `Descriptor()`,
  `Models(ctx)`, `Chat(ctx, req)`, `ChatStream(ctx, req, sink)`. An adapter is a STATELESS
  translator that NEVER meters; `boundary_test.go` structurally forbids cost/balance/tenant/byok.
- **Un-bypassable metered egress** (`internal/core/routing.go`+`egress.go`):
  `Resolve→EstimateMicro→Reserve→Credential(tenant,vendor)→openEgress→prov.Chat/ChatStream→Settle`.
  A new adapter is metered automatically the moment it's in the catalog — the router is the only
  chat path and always Reserves before the only egress constructor. Neither adapter imports the meter.
- **Catalog** (`internal/catalog/catalog.go`): `Register(ctx, provider)` calls `provider.Models`;
  `PriceSource()` bridges each model's declared list price into `meterlib.Price` via
  `ListPriceToMeterPrice`. `GET /models` is served from `Catalog.Models()`.
- **forge does NOT slurp catalogs** — it curates both Bedrock and DeepInfra models in
  `internal/catalog/models.yaml` with hand-entered per-MTok pricing. Decisive: real pricing is
  curated, not fetched (neither provider's list endpoint returns usable per-token prices).

## DeepInfra (OpenAI-compatible — mechanical, use the `onboard-vendor` skill)

- Package `internal/adapter/deepinfra/`. Copy the groq adapter shape.
- `DefaultBaseURL = "https://api.deepinfra.com/v1/openai"`; `KeyEnv = "DEEPINFRA_API_KEY"`
  (freerouter-native; accept `FORGE_DEEPINFRA_API_KEY` as cutover fallback).
- `Models(ctx)` = the slurp: `GET /models` (OpenAI list envelope), `ID = "deepinfra/"+id`,
  apply the seam credential like groq. Pulls the entire hosted catalog in one call.
- **Pricing:** `/models` returns no prices → stamp a curated per-model table (`prices.go`);
  never bill against `"0"`.
- **Token subtlety:** DeepInfra `prompt_tokens` is cache-INCLUSIVE. v1 decision: bill whole
  (slight over-bill on cached traffic); file cache-split as a follow-up rd item.

## Bedrock (AWS Converse — bespoke, NOT the generic adapter or the skill)

- Package `internal/adapter/bedrock/`: `bedrock.go` (the Provider) + `translate.go`
  (freerouter's OWN clean OpenAI↔Converse mapping — do NOT import `forge/internal/*`).
  Reference forge `internal/translate/internal_to_bedrock.go` + `converse.go` for the mapping only.
- `Descriptor()`: `Auth{Scheme:"none"}` (the AWS credential does NOT ride the ctx string — it's
  the SDK client held in the adapter), `Discovery:"static"`, `Streaming:"sse"`.
- Auth: `AWS_REGION` (default us-east-1), optional `BEDROCK_ROLE_ARN`+`BEDROCK_RELAY_ROLE_ARN`
  two-hop relay, else default credential chain. AWS SDK v2 (`config`, `credentials/stscreds`,
  `service/bedrockruntime`, `service/sts`). First heavy external dep in freerouter — flag in PR.
- **Curated catalog** (not `ListFoundationModels`, which returns non-Converse/non-streaming
  models with no pricing): seed from forge `models.yaml` `path: converse` entries + per-MTok
  rates. Note the source-of-truth link (CLAUDE.md rule 10) so drift is caught.
- **Sentinel credential:** the router calls `Credential(ctx, tenant, "bedrock")` before egress and
  502s if none is registered. Register a non-empty sentinel operator credential for `bedrock` at
  boot; `Auth.Scheme:"none"` makes `ApplyAuth` a no-op. Un-bypassability comes from the reservation
  handle, not the credential string — a metered Bedrock round-trip still Reserves→Settles→debits.
  Prove this in a test.

## Sever the runtime-Claude path

Disable the PRODUCTION `ClaudeGenerator` (`onboardsvc/claude.go`, model claude-opus-5, mounted at
`POST /api/v1/providers/onboard`): in `gateway.onboardGenerator` return nil unless a test generator
is injected; drop the `AnthropicAPIKey→NewClaudeGenerator` branch; remove `ANTHROPIC_API_KEY` from
config. Endpoint degrades to the existing clean 503 in prod — no live Claude spend possible. KEEP the
seam + `claude.go` (load-bearing for tests + the two-sided-supply design); dormant, reversible.
Update `docs/design/design.md` + `two-sided-supply.md`.

## Metering & config

- Both adapters route through the existing un-bypassable path; must populate `resp.Usage` /
  final-chunk `Usage` with real token counts for `Settle`.
- Env: `DEEPINFRA_API_KEY`, `AWS_REGION`/`BEDROCK_ROLE_ARN`/`BEDROCK_RELAY_ROLE_ARN`. Absent creds
  → provider not registered (its models 404). Live tests behind `//go:build livevendor`.

## Build outcomes (each ships with tests that RUN; live behind `-tags livevendor`)

Chain A (DeepInfra) and Chain B (Bedrock) are independent/parallel; C joins them.

- **A — DeepInfra fully onboarded:** adapter + catalog slurp + curated pricing + `/models` +
  metering proof. Local-wire conformance (httptest OpenAI list/chat/SSE), boundary test green,
  metering proof (`internal/metertest`: Resolve→Settle debits the sub-wallet, tokens match relayed
  usage, secret only at egress), `deepinfra_live_test.go` gated.
- **B — Bedrock fully onboarded:** bespoke adapter + own translate + curated catalog + pricing +
  sentinel-credential metering. Table tests through a FAKE Converse client (text/tool_use/stream),
  metering proof (debits even with `Auth.Scheme:"none"`+sentinel), `bedrock_live_test.go` gated.
- **C — gateway wiring + Claude severance (dep A+B):** construct+register both providers from env,
  set operator/sentinel credentials, bridge prices; disable production ClaudeGenerator; remove
  `ANTHROPIC_API_KEY`. Gateway integration test: boot both (fakes), `GET /models` lists both
  catalogs, a metered chat to one model of each debits the ledger. Update design docs. Full `go test ./...`.
