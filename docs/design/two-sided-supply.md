# Two-sided supply — runtime onboarding-as-a-product + provider payout (0.3)

> **Item:** freerouter-8bf (artifact:design, lane-core, 0.3 keystone). Parent: freerouter-cb8.
> Blocks the 0.3 build. This is a **design doc — no product code.**
>
> **What it designs:** the *supply side* of the marketplace — how a third-party inference
> **provider self-serves onboarding as a runtime product feature** (the provider deploys
> nothing), and how, being a marketplace participant that gets **paid**, money flows *opposite*
> the consumer debit. It generalizes the build-time `onboard-vendor` skill
> (`.claude/skills/onboard-vendor/SKILL.md`) into a runtime service.
>
> **Scope leash (inherited from `contract.md` and CLAUDE.md):** minimal, **oracle-mirrored where
> the oracle answers the question, no invented surface.** freerouter owns **UX + routing +
> provider egress**, and — since the 2026-08-21 subsumption — the **metering capability itself**,
> as the in-repo `metering/` library (tenancy + metering + ledger), driven behind the internal
> `internal/meter/seam.go` seam. This doc stands up **no** usage table, balance column, or tenant
> model *in product code* — every money fact is a call on the meter seam. Where a claim rests on
> real code it is cited `file:line`; every metering-library gap is **flagged, not side-fixed.**
>
> **METERING NOTE (2026-08-21 subsumption):** this doc was authored while metering was still an
> external `meterlib`. The mechanism is unchanged, but the meter now lives in-repo as `metering/`
> (the forge dependency is severed). Read every "forge" / "meterlib" / "linked meter" reference
> below as the **in-repo `metering/` library**; the `forge <path>` citations point at the forge
> repo that library was factored from (historical grounding, not a live dependency).
>
> **PROD STATUS (2026-08-21, freerouter-fd1):** the **runtime-Claude descriptor generator is
> DISABLED in production** — `gateway.onboardGenerator` returns nil unless a test generator is
> injected, so no live Claude call (and no live Claude spend) can occur. The
> `DescriptorGenerator` seam and `onboardsvc.ClaudeGenerator` remain intact but **dormant /
> injectable** (load-bearing for the tests and this design). Marketplace **breadth now comes from
> directly-onboarded providers** — **AWS Bedrock** (bespoke Converse adapter) and **DeepInfra**
> (OpenAI-compatible), wired into `gateway.Build` from env — with the **OpenRouter oracle** as the
> source for future breadth. This doc's runtime-generation design (§2, §D) stays the reversible
> plan for when supply self-serve is re-armed; it is not the live breadth mechanism today.

---

## 0. Source-of-truth grounding (what already exists)

The supply side is **not greenfield** — most of the mechanism is already built for the demand
side and for build-time onboarding. This doc adds only the deltas.

| Already built | Where | What it gives the supply side |
|---|---|---|
| Normalized provider descriptor (oracle §4 mirror) | `internal/adapter/schema.go:16-62` (`ProviderDescriptor`, `Auth`, `OpenAICompat`, `DataPolicy`) | the **data shape** a provider is described in — no secret, only a `key_env` reference |
| Data-driven request/response translation | `internal/adapter/fieldmap.go:16-42` (`MapRequest`, `ApplyFinishReason`) | rename/drop/finish-reason normalization driven **entirely by descriptor maps**, not code |
| Seam-credential injection at egress | `internal/adapter/credential.go:22-58` (`WithProviderCredential`, `ApplyAuth`) | the single place a secret rides onto the wire, per the descriptor's `Auth.Scheme` |
| The `Provider` interface | `internal/adapter/adapter.go:41-62` | the 4-method contract (`Descriptor`/`Models`/`Chat`/`ChatStream`) routing consumes |
| Catalog register/route/price index | `internal/catalog/catalog.go:42-131` | `Register(provider)` at cold start; `Route(modelID)`; `PriceSource` feeding the meter |
| Reference adapters | `internal/adapter/pollinations/pollinations.go`, `internal/adapter/groq/groq.go` | two concrete `Provider`s the generic adapter must reproduce as **data** |
| The meter seam (reserve→settle→record) | `internal/meter/seam.go:38-69` | consumer debit + credential resolution — the demand-side money path |
| forge money-IN (top-up) | forge `internal/billing/credit_manual.go:26`, `credit_base.go:19` (`CreditSource.CreditAccount`), `store_memory_balance.go:110` (`AddBalance`), `polar_webhook.go:229` | credits a **consumer** wallet on payment — the inbound rail |
| forge margin/spread accounting | forge `internal/billing/rollup_rmj_regression_test.go:143` (`Margin.ChildRevenue`) | the nested-resale **spread is already computed** per node in the rollup |

The one-line thesis: **the descriptor (`schema.go`) is already the DATA the onboard-vendor skill
emits by hand. 0.3 makes ONE generic adapter interpret it, and lets Claude — at runtime — write
and validate it.** Registering a provider becomes "add a validated descriptor to the catalog
store," zero compilation.

---

## 1. Q1 — Adapters as DATA, not compiled Go

### 1.1 The problem the current design leaves

Today every vendor is a **compiled Go package** implementing `adapter.Provider`
(`pollinations.go`, `groq.go`). The onboard-vendor skill's own DoD says "no hand-editing beyond
what these steps produce" (`SKILL.md:169`) — but *emitting a Go file, running `go test`, and
redeploying the binary* is inherently a **build+deploy** step. A runtime self-serve provider
cannot compile or deploy. So the unit of registration must stop being *a Go package* and become
*a data record.*

The pieces already point this way: `fieldmap.go` is "PURE functions parameterized entirely by the
descriptor's `OpenAICompat` maps, so onboarding a vendor that renames or drops params is DATA
(a field_map entry), not new code" (`fieldmap.go:3-6`). Pollinations proves the descriptor already
carries everything: paths, auth scheme, streaming mode, field maps (`pollinations.go:82-113`). The
**only** reason pollinations needs Go is its **bespoke `/models` discovery shape**
(`pollinations.go:116-127`, `vendorModel`) — a genuinely non-OpenAI JSON body that needs custom
decoding.

### 1.2 The design: ONE generic descriptor-driven adapter

Add `internal/adapter/generic` — a single `Adapter` that **implements `adapter.Provider` by
interpreting a `ProviderDescriptor` plus a model list**, calling the *existing* data-driven
helpers. It contains **no per-vendor code**:

```
generic.Adapter{ Descriptor ProviderDescriptor; Models []Model; HTTP *http.Client }

Descriptor()            → returns the stored descriptor verbatim
Models(ctx)             → per descriptor.OpenAICompat.Discovery (see 1.3)
Chat(ctx, req)          → req.ToMap() → adapter.MapRequest(m, FieldMap, UnsupportedParams)
                          → POST BaseURL+ChatCompletionsPath
                          → if s,ok := adapter.ProviderCredential(ctx); ok { adapter.ApplyAuth(r, Auth, s) }
                          → decode adapter.ChatResponse → adapter.ApplyFinishReason per choice
ChatStream(ctx,req,sink)→ same egress; SSE line-scan; data:-prefixed; [DONE] sentinel; sink per event
```

This is **literally the body of `pollinations.go:214-297` with the vendor-specific `vendorModel`
decode removed** — it reuses `MapRequest`, `ApplyFinishReason`, `ProviderCredential`, `ApplyAuth`
unchanged. The boundary holds for free: the generic adapter has no cost/tenant/balance field, so
`internal/adapter/boundary_test.go` passes structurally, exactly as it does for a hand-built one.

### 1.3 The one real delta the descriptor needs: `Discovery` + inline models

The generic adapter cannot decode a *bespoke* discovery body (that is code). So `OpenAICompat`
grows one enum and the `Onboarding` bundle carries the model list as data. Extend
`schema.go`:

```go
// OpenAICompat gains:
Discovery string `json:"discovery"` // "openai_list" | "static" | "none"
```

- **`openai_list`** — vendor exposes the standard OpenAI `{"object":"list","data":[{"id":…}]}`
  at `ModelsPath` (Groq/OpenAI shape, `SKILL.md:65`). The generic adapter decodes it and
  normalizes to `adapter.Model` with the operator list price stamped from the descriptor. **No
  code per vendor.**
- **`static`** — the descriptor **carries the model list inline** (`Onboarding.Models`,
  `adapter.go:67-71`, already present). Covers vendors with a bespoke discovery body
  (Pollinations) or none: the provider enters the models + list price **in the app**, and the
  generic adapter serves that static list. This is how Pollinations is re-expressed **as data**.
- **`none`** — single-model / no discovery; inline list of one.

**Coverage claim (grounded):** Groq → `discovery: openai_list`. Pollinations → `discovery:
static` with its models entered in-app. Both reference adapters become **pure descriptors** with
zero Go — this is the concrete acceptance test for outcome A (§6).

**Out of scope — the `d36` shim.** A vendor whose *chat wire* is not OpenAI-compatible (a
different request/response body, not just renamed keys), or whose discovery is bespoke *and* whose
model set is too large to enter statically, still needs a **compiled translation shim** — the
non-OpenAI-compat case the contract already parked (`contract.md:534-536`, "Non-OpenAI-compatible
vendors are out of 0.1… a translation shim's home is a real design question → candidate item").
That is `d36`, explicitly **not** this doc's concern. The generic adapter serves the OpenAI-compat
long tail, which is the bulk of the supply funnel.

### 1.4 Dynamic registration — how a descriptor becomes routable with no compile

The catalog is built once at cold start and read-only after (`catalog.go:35-36`;
`contract.md` CONTRACT-SLESS-3: "freerouter's own state is read-only routing/catalog config,
loaded read-only at cold start **or from an external store**"). Registration therefore is:

1. A validated descriptor is written to an **external descriptor store** (Azure Table/Blob — the
   same externalization the contract already assumes for read-only catalog config,
   `contract.md` CONTRACT-SLESS-2/3). freerouter stores no secret there — only the descriptor
   (`schema.go:16` guarantees no secret, only `key_env`).
2. At cold start (or an explicit catalog refresh), freerouter **loads every descriptor**, wraps
   each in `generic.Adapter`, and calls the *unchanged* `catalog.Register(genericAdapter)`
   (`catalog.go:50`). Because FC1 scales to zero and cold-starts frequently
   (`contract.md` §6), a newly-written descriptor becomes routable on the next instance with **no
   binary rebuild and no deploy** — the "zero compilation" property.
3. The credential *secret* is a **separate, one-time registration** into the linked meter's store
   (`contract.md` CONTRACT-CRED-3, C-12: "catalog-add and credential-register are independent
   operations; the meter carries no per-vendor code"). Onboarding writes the descriptor; the
   provider's key (if operator-custody resale) or the operator's key is registered to the seam
   credential store out-of-band. **Claude never sees the secret** (§2.4).

This satisfies contract **C-12** verbatim for runtime: adding a provider is a catalog-store write,
not a library change.

---

## 2. Q2 — Claude at runtime: generate + validate the descriptor

> Grounded in the `claude-api` skill (current models/pricing/API shape, cached 2026-06-24).
>
> **DORMANT IN PROD (freerouter-fd1):** the runtime-Claude call described in this section is **not
> wired at boot** — `gateway.onboardGenerator` constructs no `ClaudeGenerator`, so the onboard
> endpoint degrades to its clean 503 in production (no live Claude spend). The seam below stays
> intact and injectable; this is the reversible plan for re-arming supply self-serve, not today's
> live path. Present breadth is directly-onboarded Bedrock + DeepInfra.

### 2.1 What Claude does

The build-time skill has a *human agent* read the vendor's docs and hand-write the descriptor.
The runtime service replaces that agent with a **single stateless Claude API call** that:

1. **Reads the provider's submitted API surface.** The provider submits `base_url`, `auth.scheme`
   (+ `header_name`/`query_param`/`key_env` ref), and **a link to its published API docs** (or a
   pasted sample request/response). Claude fetches the docs URL with the **web-fetch server tool**
   (`web_fetch_20260209`, dynamic-filtering variant for Opus 5 — note: web fetch only fetches URLs
   already present in the conversation, so the provider-submitted URL is placed in the prompt).
2. **Emits a `ProviderDescriptor` as structured output.** The call uses **structured outputs**
   (`output_config: {format: {...}}`) with a JSON schema **derived directly from `schema.go`'s
   `ProviderDescriptor`/`OpenAICompat`/`DataPolicy`** — so Claude cannot emit a field the schema
   doesn't have, and in particular **cannot emit a metering field** (there is none in the schema
   to emit). This is the primary guardrail: the descriptor is structurally a pure translator.
3. **Emits the conformance expectations** alongside: the model list (for `discovery: static`), a
   sample chat request, and the expected OpenAI-shaped response keys — i.e. the inputs the §2.3
   probe asserts against.

### 2.2 Where the call lives (stateless / serverless-friendly)

- **Model:** `claude-opus-5` (the skill's non-negotiable default; $5/$25 per MTok). Descriptor
  generation is a bounded, schema-constrained emission — a good fit for a single request. Effort
  `high` is sufficient; this is not a long-horizon agentic task, so **no agent loop, no Tool
  Runner** — one `POST /v1/messages` with the web-fetch tool declared and `output_config.format`
  set. (A cost-sensitive operator may drop to `claude-sonnet-5` / `claude-haiku-4-5`; opus-5 is
  the default per the skill.)
- **Placement:** onboarding is an **out-of-band async job, never the hot request path.** It fits
  the same FC1 stateless-streaming host as the gateway (`contract.md` §6): a single Claude call +
  a probe, no server-side session, credentials read from the environment
  (`ANTHROPIC_API_KEY`/profile). The provider polls status; the completion is a written descriptor
  record, not in-memory state (`contract.md` CONTRACT-SLESS-2).
- **It is NOT in the metered egress path.** The Claude call is freerouter's own inference spend
  (onboarding cost of doing business), entirely separate from the consumer's metered chat. It
  touches no tenant sub-wallet.

### 2.3 The gate: run the emitted conformance test against a live probe BEFORE go-live

A generated descriptor is **not trusted until it passes a live probe** — the runtime analogue of
the skill's Step 3+5 (`SKILL.md:92-138`). The onboarding job, after emitting the descriptor:

1. Wraps it in `generic.Adapter` pointed at the provider's **real** `base_url`, with the
   provider-submitted credential injected via `adapter.WithProviderCredential` (exactly as the
   router will, `credential.go:22`).
2. Runs `Models(ctx)` (discovery normalizes to oracle §1.3) and **one real probe chat** (+ a
   stream probe if `streaming: sse`), asserting an OpenAI-shaped response with a relayed `usage`
   block and **no `cost`/`is_byok`** leak (the metering-leak guard, `SKILL.md:100`).
3. Runs the **seam metering proof** against the `internal/metertest` fixture
   (`internal/metertest/fixture.go:132`, `RunMeteredChat`): drives
   `Resolve→EstimateMicro→Reserve→Credential→Chat→Settle` through the generic adapter and asserts
   the op-root sub-wallet was debited and exactly one usage event recorded — proving egress rides
   the seam, not a bypass. This reuses the existing fixture with **zero new metering code.**

**Only if the probe passes** does the descriptor get marked live in the catalog store. A failing
probe returns the specific failure to the provider (bad auth, non-OpenAI response shape, discovery
mismatch) for correction — the same feedback loop the human skill gets from `go test`, automated.

### 2.4 Guardrails (the generated descriptor is a pure translator)

| Guardrail | Mechanism | Grounded in |
|---|---|---|
| No metering field can be generated | structured-output schema = `ProviderDescriptor`, which has no cost/tenant/balance/byok field | `schema.go:16-62`; `boundary_test.go` re-asserts on the stored descriptor |
| Mirrors the oracle | the schema *is* the oracle §4 mirror; Claude fills a copy of it, inventing no surface | `adapter.go:6-12`, `schema.go:5-8` |
| Egress routes through the seam | descriptor only *declares* `Auth`; the secret materializes only in `Meter.Credential` at egress | `contract.md` CONTRACT-CRED-1; `credential.go` |
| Claude never sees the secret | the provider's key is registered to the seam credential store out-of-band; only `key_env`/scheme go to Claude | `schema.go:38-39` (`KeyEnv` is a reference, never the secret) |
| Generated ≠ trusted | live probe + seam-metering proof gate go-live | §2.3, `SKILL.md:92-138` |
| Prompt-injection surface | the docs URL and pasted samples are **untrusted provider input**; Claude emits only into the fixed schema, and the probe (not Claude's word) decides go-live | structured output + §2.3 gate |

---

## 3. Q3 — Provider accounts + PAYOUT direction

### 3.1 Is a provider a forge tenant? — Yes, a tenant node.

**Ruling: a provider is a forge tenant** (an account node in the same infinitely-nested tree the
consumers live in). This is the minimal, no-new-model answer: forge's tree is the one place
accounts, balances, and up-tree resolution already exist
(`contract.md` §3.1, forge `internal/account/account.go:85-93`). A provider account is just a node
whose **wallet accrues earnings** rather than being drawn down by spend. No parallel "provider
table" — that would violate the one boundary (CLAUDE.md: "If you catch yourself writing a usage
table or a balance column in freerouter, stop").

freerouter's role stays UX-only: it presents the provider account and its earnings; the balances
and the ledger are the linked meter's, read through the seam.

### 3.2 The money flow — three legs, two already built

```
 consumer pays (top-up)      operator keeps spread          provider is paid out
   ──────────────▶  wallet  ──────────────▶  margin   ──────────────▶  provider
   CreditSource.CreditAccount   rollup Margin.ChildRevenue      ??? NO PRIMITIVE
   (forge, EXISTS)              (forge, EXISTS)                 (GAP — §3.3)
        │                            │
        └── consumer debit per chat: Reserve→Settle→RecordUsage (seam, EXISTS)
```

- **Leg 1 — consumer money-in (EXISTS).** `CreditSource.CreditAccount(ctx, accountID,
  amountMicro, reference)` credits a consumer wallet, idempotent by reference
  (forge `credit_base.go:19`, `credit_manual.go:26`); `AddBalance` is the ETag-guarded primitive
  (`store_memory_balance.go:110`), and the Polar webhook is the payment→credit rail
  (`polar_webhook.go:229`). **Note:** `AddBalance` *rejects negative amounts*
  (forge `balance_test.go:316`) — it is money-**in** only.
- **Leg 2 — consumer debit + spread (EXISTS).** Every chat runs `Reserve→Settle→RecordUsage`
  through the seam (`seam.go:49-53`); the usage event is attributed to the **consumer's**
  `AccountID`/`BillingAccountID` with `CostUSD` (`contract.md` §2.2 row `Settle (record)`). The
  **spread** between what a nested consumer pays and the node's own cost is **already computed** as
  `Margin.ChildRevenue` in the rollup (forge `rollup_rmj_regression_test.go:143`, forge-9na fix).
- **Leg 3 — provider payout (GAP).** Nothing pays the provider.

### 3.3 The gap (flagged, not side-fixed) — payout has no primitive, in three parts

**GROUNDED GAP — provider payout is a genuine forge/meterlib deficiency.** Money flows *opposite*
the consumer debit and forge has no rail for that direction beyond consumer top-up:

1. **No provider-earning attribution.** The recorded `UsageEvent` is attributed to the *consumer*
   account and records the serving provider only as a **`Vendor` string**
   (`seam.go:238-243`, `fixture.go:238-243`; `contract.md` §2.2 `RecordUsage`). There is **no
   account that accrues a payable** for the tokens a provider served. A provider-earning entry —
   "provider account P earned `wholesaleCostMicro` for this generation" — does not exist.
2. **No money-OUT disbursement.** `CreditAccount`/`AddBalance` move value **into** internal
   wallets and reject negatives; the Polar integration is an **inbound webhook** only
   (`polar_webhook.go`). There is **no** outbound transfer rail (Polar payout / Stripe Connect /
   bank disbursement) to send a provider its earned balance to an external account.
3. **The seam exposes no credit/payout method at all.** `internal/meter/seam.go:38-69` is
   debit-direction only (`Reserve`/`Settle`/`Release`) plus reads (`Balance`/`Generation`). Even
   consumer top-up (`CreditAccount`) is **not yet surfaced** on freerouter's seam (that arrives
   with 0.4 billing). A payout method (`AccrueProviderEarning`, `ProviderEarnings`, and a
   disbursement trigger) is entirely new seam + linked-library surface.

**Ruling for 0.3 vs. reserved:**

- **0.3 builds (behind a flag):** the provider **account model** (§3.1) and **earning accrual** —
  extend the seam so each `Settle` also credits the serving provider's earning balance (derived
  from the settled cost and the operator's declared spread), recorded in the linked meter's store.
  This is internal accounting, not spend-committing, and is buildable + testable against the
  `metertest` fixture. It closes gap-parts (1) and (3) as a designed library capability
  (analogous to how the contract designs BYOK ahead of forge having it, `contract.md` §9.2).
- **RESERVED to the operator — do NOT execute autonomously:** the **payout disbursement rail**
  (gap-part 2) is externally-visible + spend-committing (money leaving to a provider's external
  account) — reserved per OS-level authority and matching the roadmap exactly:
  **0.4 = "billing + payout live (two-sided money)… payout ← the operator's spread… **yes** —
  payment/payout go-live reserved"** (`docs/release-roadmap.md:109`). 0.3 designs and accrues;
  0.4/operator turns on disbursement. → this is the escalation the conductor raises as a gate
  (§7 outcome H).

> **Flagged conflict check:** none. The roadmap already places payout go-live at 0.4 and marks it
> reserved; this doc's ruling (0.3 accrues, 0.4 disburses) is consistent with `release-roadmap.md`
> and CLAUDE.md's reserved list. The **new** finding this doc surfaces is that the accrual/earning
> ledger itself is a forge gap that must be built before 0.4 can disburse anything real.

---

## 4. Q4 — The in-app self-serve flow (browser)

### 4.1 Oracle check: there is NO supply-side seller surface to mirror

The OpenRouter oracle's only provider-key surface is **consumer BYOK** — "attach your **own**
upstream provider keys" so *you* pay the upstream (`openrouter-oracle.md:256`, §2.6; the
`include_byok_in_limit`/`byok_usage` MOAT-DIVERGE row, `:291`). That is a *buyer* bringing keys,
**not a third party listing inference to get paid.** OpenRouter exposes no "become a provider,
list models, receive payout" self-serve flow in the oracle. **So the supply-side seller flow is a
pure moat delta with no mirror** — design it minimal, and reuse the mirrored *consumer* screens
(catalog, model detail, keys) wherever a shape already exists.

### 4.2 The minimal flow (moat delta only)

1. **Become a provider** — the participant signs up; freerouter provisions a **forge tenant node**
   for them (§3.1), reusing the demand-side signup/tenant provisioning (0.2, `release-roadmap.md`
   Marketplace-UX `52c`). One account is both buyer and seller; the provider role is an attribute,
   not a separate identity.
2. **Submit the API surface** — a form: `base_url`, `auth.scheme` (+ header/query/key ref),
   streaming yes/no, a **docs URL or pasted sample**, and (for `discovery: static`) the model list
   + the provider's **wholesale price** per model. This is the entire human input.
3. **Generate** — freerouter runs the §2 Claude call → a draft `ProviderDescriptor`. Shown to the
   provider for confirmation (mirrors the oracle model-detail/catalog shape,
   `openrouter-oracle.md` §2.1-2.2, so the provider previews exactly how their models will list).
4. **Probe** — the §2.3 live conformance + seam-metering proof runs; pass/fail with specific
   feedback surfaced in-app. The provider fixes and retries — no operator, no code.
5. **List for sale** — on pass, the descriptor is written live to the catalog store (§1.4); the
   provider's models appear in the catalog **for sale** with the operator's list price (their
   wholesale + the operator spread).
6. **Connect payout account** — the provider links an external payout destination.
   **Disbursement is inert until the 0.4 operator gate** (§3.3); 0.3 shows accrued earnings
   (read-only) but pays nothing out.

The gate for 0.3 (from `release-roadmap.md:108`): "a provider onboards itself end-to-end in a
browser, no operator/code action, and a consumer chat routes through the freshly self-listed
vendor into the ledger." Steps 1-5 deliver exactly that; step 6's disbursement is the 0.4 delta.

---

## 5. Boundary invariants the supply side must never cross

Re-stated so the 0.3 conformance suite can assert them (extends `contract.md` §8):

- **S-1.** The supply side stands up **no** metering/ledger/earning store in freerouter. Provider
  earnings live in the **linked meter's store**, read/written only through the seam — same rule as
  the demand side (`contract.md` CONTRACT-SEAM-1, CONTRACT-USAGE-2).
- **S-2.** A generated descriptor carries **no** metering/tenant field (structurally impossible —
  schema has none; `boundary_test.go` re-asserts on the stored record).
- **S-3.** Registering a provider is a **catalog-store write + a separate credential registration**
  — no library change, no per-vendor code (`contract.md` C-12, extended to runtime).
- **S-4.** The runtime Claude call **never receives a provider secret** — only `key_env`/scheme and
  the docs URL (§2.4).
- **S-5.** A descriptor is **not routable until the live probe + seam-metering proof pass** (§2.3).
- **S-6.** Provider payout **disbursement** is operator-gated (0.4) and inert in 0.3; accrual is
  internal only (§3.3).

**Supply gate LANDED (freerouter-8e3).** These invariants are now an executable suite in
`internal/conformance/supply_test.go`, mirroring the demand-side `C-*` gate and driven against the
REAL supply pieces over the linked in-process meter (`internal/metertest`, nothing mocked at the
meter boundary). The suite renumbers the §5 invariants into six test-actionable assertions, each a
rejection or a guarantee:

| Test (`TestS0N_*`) | Proves | §5 invariant(s) |
|---|---|---|
| **S-1** `DescriptorIsPureTranslator` | a metering/tenant key injected into raw descriptor JSON is rejected by `onboarding.ValidateRaw`; a clean descriptor validates | S-2 |
| **S-2** `OnlyValidatedDescriptorsGoLive` | a validate-fail (seam-skip) and a probe-fail descriptor each persist nothing to `descstore` and never become routable | S-5 |
| **S-3** `ClaudeNeverReceivesSecret` | `onboardsvc.GenerateInput` has no secret field (structural); a real onboard never leaks the submitted secret to the generator | S-4 |
| **S-4** `EgressRoutesThroughSeam` | a seam-skipping descriptor is rejected; a routed chat drives Resolve→Reserve→Credential→Settle and meters exactly one linked-ledger event | S-1, S-3 |
| **S-5** `EarningAccrualCorrectAndLedgerOnlyPayout` | consumer debited full cost, provider credited cost−spread (share+cut==cost), no second usage event; and (advanced by 0.4, `payment-payout.md`) the `Provisioner` seam carries the money-OUT **ledger leg** (`Disburse`, floored so a payout ≤ accrued balance) but NO payment-processor method — real external transfer stays on `internal/pay`, operator-reserved | S-1, S-6 |
| **S-6** `OnboardIsProviderGatedAndIsolated` | a non-provider onboard is 403 with the store untouched; a provider onboards + owns its descriptor; providers don't see each other's owned descriptors | S-3 |

---

## 6. 0.3 outcome breakdown (for the conductor to swarm-plan)

Outcome-scoped items (each a verifiable end state, one session, agent-type in brackets). Ordering
edges noted; A is the keystone the rest build on.

| # | Outcome | Agent | Depends on | Gate / test |
|---|---|---|---|---|
| **A** | **Generic descriptor-driven adapter** — `internal/adapter/generic.Adapter` implements `adapter.Provider` from a `ProviderDescriptor` + model list, reusing `MapRequest`/`ApplyAuth`/`ApplyFinishReason`; `OpenAICompat.Discovery` enum (`openai_list`/`static`/`none`) + inline `Onboarding.Models`. | implementer | — | Groq **and** Pollinations re-expressed as **pure descriptors** (zero vendor Go) pass the same always-green local-wire conformance the hand-built adapters pass; `boundary_test.go` green. |
| **B** | **Descriptor catalog store + cold-start load** — external descriptor store; freerouter loads all descriptors at cold start, wraps each in `generic.Adapter`, `catalog.Register`s; a newly-written descriptor is routable on next cold start / refresh, no rebuild. | implementer | A | A descriptor written to the store becomes `Route()`-able on a fresh catalog build; freerouter declares no in-binary vendor list (C-12 runtime). |
| **C** | **Descriptor validator + live conformance probe runner** — schema-validate a descriptor (boundary: no metering field), then run the generic adapter against the provider's real endpoint (`Models` + probe chat/stream) **and** the `metertest` seam-metering proof; pass/fail with specific failure reasons. | implementer | A | A good descriptor passes; a broken one (bad auth / non-OpenAI response / discovery mismatch) fails with the specific reason; the seam-metering proof debits the fixture wallet. |
| **D** | **Runtime Claude descriptor-generation service** — stateless `POST /v1/messages` (`claude-opus-5`, `output_config.format` = `ProviderDescriptor` schema, `web_fetch_20260209` for the submitted docs URL); emits descriptor + conformance expectations; no agent loop; no secret sent to Claude. | implementer | A, C | Given a real provider's submitted surface, emits a schema-valid descriptor that passes C's probe; guardrails S-2/S-4 asserted. |
| **E** | **Provider account model** — a provider is a forge **tenant node** (provider-role attribute); provisioning reuses demand-side tenant creation; freerouter stores no provider table. | implementer | — | A provisioned provider resolves as a tenant node through the seam; no freerouter-side provider/earning table (S-1). |
| **F** | **Provider-earning accrual (behind flag)** — extend the seam so `Settle` also credits the serving provider account's earning balance (settled cost + declared spread), recorded in the linked meter's store; new library capability (flagged forge gap §3.3 parts 1+3). | implementer | E | A metered chat accrues the provider's earning entry in the linked store, attributed to the provider account; asserted against `metertest`. **Flag:** requires new meterlib earning-ledger primitive. |
| **G** | **In-app self-serve onboarding flow (browser)** — submit surface → generate (D) → probe (C) → preview listing (oracle catalog/detail shape) → list for sale; payout-account connect stub (inert). | implementer (web) | B, C, D | A provider onboards end-to-end in a browser with no operator/code action, and a consumer chat routes through the freshly self-listed vendor into the ledger (`release-roadmap.md:108` gate). |
| **H** | **Payout disbursement — DESIGN + operator gate ONLY** — specify the money-OUT rail (Polar payout / Stripe Connect) and raise the operator go-live gate; **build nothing spend-committing.** | conductor/gate | F | `rd gate` raised for the 0.4 payout go-live; §3.3 disbursement rail spec recorded. **RESERVED — not executed in 0.3.** |
| **I** ✅ | **Supply-side boundary conformance** — assert S-1..S-6 (extends `contract.md` §8 with the `S-*` IDs). **LANDED (freerouter-8e3):** `internal/conformance/supply_test.go`, six `TestS0N_*` green against the real pieces + linked meter. | implementer | A–G | All S-* assertions green; no metering/earning table in freerouter; descriptor carries no metering field; probe gates routability. |

**Serial spine:** A → (B, C) → D → G. E → F (F flagged/gapped). H is the reserved gate off F.
I rides on all. F and H carry the flagged forge payout gap — F is the buildable accrual half, H is
the operator-reserved disbursement half.

---

## 7. Open questions & flags (raised, not resolved here)

1. **forge earning-ledger primitive (gap, §3.3).** meterlib has money-in (`CreditAccount`) and
   margin accounting (rollup) but **no provider-earning ledger** and **no money-out**. Outcome F
   designs the accrual as a new library capability; the **disbursement rail is a real forge gap +
   an operator-reserved go-live** (H). → escalate as the 0.4 gate; flag before F ships that the
   linked library must gain the earning-ledger write.
2. **Spread configuration.** Where the operator's spread (provider wholesale → consumer list
   price) is declared and resolved — plausibly the same up-tree resolution as pricing
   (`account.go:85-93`) and the existing `Margin` rollup. Grounds in existing code; confirm during
   F, don't invent a new mechanism.
3. **Refresh latency of the catalog store (§1.4).** Cold-start reload makes a new descriptor
   routable on the next FC1 instance; whether an explicit warm refresh is needed for operator
   comfort is an implementation call for B — not a design change.
4. **d36 non-OpenAI shim** remains out of scope (`contract.md:534-536`); the generic adapter
   covers only the OpenAI-compat surface. Revisit post-0.3.
5. **Provider identity/trust.** A self-serve provider is untrusted input; §2.4 + §2.3 keep the
   blast radius to a probe-gated descriptor with no secret exposure. Abuse controls (rate-limiting
   onboarding, provider vetting) are a product-policy question for the operator, not this seam.
</content>
</invoke>
