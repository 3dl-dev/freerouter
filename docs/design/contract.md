# The forge↔freerouter contract (0.1) — the in-process METER SEAM

> ## ↻ REVISED FOR THE LIBRARY PIVOT (2026-08-20)
> The earlier draft of this contract was written against **forge-as-a-called-service** (freerouter
> makes HTTP calls to a running forge; its old §10.1 posed an A/B "which way do we call forge"
> choice). **The operator ruled that axis wrong** (see `design.md` §4, REVISED): forge is an
> **embedded metering LIBRARY that freerouter links in-process**, not a service it calls. This
> document is the **re-derivation** around library-linking. What survived the pivot is reused
> verbatim: the un-bypassability *argument* (custody + the leaf can only egress through the operator's
> binary), the **MIRROR/DIVERGE** tagging against the OpenRouter oracle, the grounded forge-code
> citations, and the **C-\*** conformance structure. What was withdrawn is replaced: the "call
> direction" question, HTTP reserve/settle to a running forge, and the SSE-passthrough-relay-*of-forge*
> — all gone. freerouter now owns provider egress directly; the meter is a **function call in the same
> address space**, sitting in that egress path.
>
> **Item:** freerouter-831 (lane-contract, SERIAL SPINE — gates `ffa` and all of 0.1).
> **This contract is what the forge-extraction item (FX) implements.** Every assertion below is
> phrased so the child conformance suite (`freerouter-2a5`/`4bf`/`4c2`/`ffa`) can execute it against
> the **in-process linked meter**.
>
> **Scope leash:** This contract is a **copy of the OpenRouter oracle** (`openrouter-oracle.md`)
> everywhere the oracle already answers the question. It designs **only the metering integration** —
> the seam interface, credential custody, the usage/stream surface sourced from the linked meter's
> store, and the in-process un-bypassability argument. Threat model is a **cooperative-but-untrusted
> leaf tenant + an honest operator**; no exotic/nation-state hardening, no invented surface.
>
> **Grounding:** `openrouter-oracle.md` (API/UX baseline), `serverless-hosting.md` (the stateless
> streaming pattern, inherited not re-solved), `design.md` §3–§4 (locked separation of concerns +
> the library ruling), `CLAUDE.md` (the one boundary). All forge-side shapes are grounded in the
> forge repo at `/home/baron/projects/forge` (cited `forge:<file>:<line>`), read-only. **The pivot
> makes those symbols the thing FX extracts into an importable package — the contract names them.**

---

## 0. What this document is — and the one boundary it must never cross

freerouter owns **UX + routing + provider egress**. forge owns **tenancy + metering + ledger** —
now delivered as a **linked library**, not a running service. This contract states **only how
freerouter's egress path drives the linked meter**. It defines **no** usage table, **no** ledger,
**no** tenant or sub-wallet model — those are the linked forge package's, referenced here, never
reimplemented. Every place the browser demo or the router needs a number that describes *who is
billed, how much, or what remains*, the answer is **"ask the linked meter"** (a Go call into forge's
code), never "freerouter stores it."

The genuine design surface is the **seam** — the Go interface in freerouter's egress path — plus
four rulings that pin its semantics to forge's real code:

| # | Delta | The question it answers |
|---|---|---|
| D1 | **The meter seam** | What is the in-process interface that gates + records every token, and how does it map to forge's real reserve/settle/record symbols? |
| D2 | **Credential custody per tenant depth** | Where do provider secrets live — operator-root default, BYO-per-tenant opt-in — and how does the seam select by tenant depth? |
| D3 | **Nested sub-wallet resolution** | How does one Bearer key resolve, inside the linked library, to a node in forge's infinitely-nested tenant tree? |
| D4 | **Usage + streaming surface** | What is the smallest read/stream surface the 0.1 browser demo needs, sourced **from the linked meter's store**? |
| D5 | **Stateless serverless realization** | How does all of the above hold inside one scale-to-zero streaming binary with the meter linked in? |

Everything else — the `POST /chat/completions` request schema, SSE framing, `GET /models`, the
`provider` routing object, the catalog/detail/playground screens — is **MIRROR** (§7).

---

## 1. The request path (the load-bearing picture) — in-process

A single routed + metered streaming chat completion, 0.1. **One operator binary.** The meter is a
linked package inside it; the dotted box is a function-call boundary, **not** a network hop:

```
                                    ┌───────────────── freerouter binary (operator-run) ─────────────────┐
   (1) Bearer key, OpenAI body      │                                                                    │
  ┌────────┐  ───────────────────▶  │  route select ──▶ ┌·············· linked forge meter ··············┐ │
  │ client │                        │  + adapter map    :  (2) Resolve key → tenant node                 : │
  │  / web │                        │        │          :  (3) Reserve(estimate) → gate on sub-wallet    : │   (5) provider call
  │  chat  │  ◀───────────────────  │        ▼          :  (4) Credential(tenant,vendor) ──────────────────────────────────▶ ┌──────────┐
  └────────┘  (8) OpenAI SSE relay  │  egress relay ◀───:  (7) Settle(actual) → debit + RecordUsage      : │  ◀──────────  │ upstream │
                                    │        ▲          └··············································· ···┘ │  (6) provider │ provider │
                                    │        └─────────────────── provider SSE ────────────────────────────┘     SSE       └──────────┘
                                    └────────────────────────────────────────────────────────────────────┘
```

1. Client (or freerouter's own web chat) hits freerouter's OpenAI-compatible endpoint with a Bearer
   key and a mirrored OpenAI request body.
2. freerouter hands the Bearer key to the seam's **`Resolve`**, which calls the linked
   `identity.IdentityResolver` (`forge:internal/identity/resolver.go:29-33`) → a tenant node
   (`identity.KeyRecord{AccountID, ParentAccountID, …}`, `forge:internal/identity/identity.go:60`).
   freerouter models none of this.
3. freerouter makes its **routing decision** and calls the seam's **`Reserve(tenant, estimate)`**,
   which pre-decrements the resolved **nested sub-wallet** (§3). Insufficient → `402`, no tokens.
4. freerouter calls the seam's **`Credential(tenant, vendor)`** to materialize the provider secret
   **inside the process, at egress** (§4). The leaf never holds it.
5. **freerouter itself** calls the upstream provider (it owns routing + egress now — the old
   "provider call runs inside forge" is withdrawn), applying the adapter's request field-map.
6/7. As the provider streams, freerouter relays chunks to the client and, on completion (or abort),
   calls the seam's **`Settle(res, actual)`**, which debits the actual metered cost against the
   sub-wallet and **records the usage event** into the linked meter's store (§3.3).
8. freerouter relays the OpenAI-normalized SSE to the client, unbuffered; the final usage chunk
   carries the seam's settled `usage.cost` / `usage.is_byok`.

**The load-bearing property (D1 + D2, in-process):** the provider secret in step 4 materializes
**only inside the linked `Credential` call**, and — by D2 — the **leaf tenant holds no provider
credential**. The leaf's only route to tokens is the operator's freerouter binary, whose egress path
**structurally calls `Reserve` before it can obtain a credential and open a stream**. There is no
separate service to skip and **no network hop to route around** — the meter is a function call the
egress path depends on. Metering is un-bypassable **by construction of custody + single-binary
linkage**.

> **Threat-model precision (why "un-bypassable" is about the leaf, not the operator).** The charter
> threat model is a **cooperative-but-untrusted leaf tenant + an honest operator**. The linked meter
> is operator-run code in the operator's binary. "Un-bypassable" therefore means **the leaf cannot
> obtain tokens without being metered** — which holds because the leaf never holds provider
> credentials (D2) and the egress path gates every token on `Reserve`/`Settle`. It does **not** mean
> defending the meter against freerouter itself: under library-linking they are the *same process*
> and the operator is honest, so a forge-independent token count is explicitly out of scope (the
> operator supplies observed token counts to `Settle`, exactly as forge's own handler does today,
> `forge:internal/handler/completions.go:303-318`). This is the honest-operator model, unchanged
> from the pre-pivot draft.

---

## 2. D1 — The meter seam interface (the thing FX implements)

### 2.1 The interface

The seam is a **single Go interface** in freerouter's egress path. freerouter depends only on this
interface; **FX provides the implementation by composing the extracted forge symbols** named in
§2.2. Illustrative Go (freerouter package `meter`; names are the contract, exact spelling is FX's to
finalize so long as the mapping in §2.2 holds):

```go
// TenantRef is an opaque handle to a resolved forge tenant node. freerouter never
// inspects its interior (no AccountID arithmetic, no parent walking) — it only passes
// it back to the seam. Backed by forge's identity.KeyRecord.
type TenantRef interface{ isTenantRef() }

// Reservation is an opaque handle to an open reserve→settle lifecycle. Backed by
// forge's balance + spending reservation IDs and the resolved BillingAccountID.
type Reservation interface{ isReservation() }

// Usage is the observed provider result freerouter hands the meter to settle against.
type Usage struct {
    InputTokens, OutputTokens, CacheReadTokens, CacheWriteTokens int
    ModelID  string // catalog model that served (for the meter's own cost computation)
    Vendor   string
}

// Meter is the in-process seam. Every method is a function call into linked forge code;
// none is an HTTP request. Errors carry an oracle-mirrored HTTP status for the relay.
type Meter interface {
    // Resolve maps an opaque Bearer token to a tenant node, or a 401-class error
    // (invalid / unknown / revoked). freerouter keeps no key store of its own.
    Resolve(ctx context.Context, bearer string) (TenantRef, error)

    // Reserve gates the request: budget cap + nested sub-wallet balance, pre-decrementing
    // an estimate. Returns an open Reservation, or a 402-class ErrInsufficient (budget
    // exceeded OR balance depleted) evaluated against the nested tenant's sub-wallet.
    Reserve(ctx context.Context, t TenantRef, estCostMicro int64) (Reservation, error)

    // Settle finalizes with the actual metered cost: debits the delta, and records a
    // usage event into the linked meter's store. Handles partial/aborted streams
    // (actual reflects tokens delivered). Returns the settled cost + is_byok for the
    // final usage chunk.
    Settle(ctx context.Context, r Reservation, u Usage) (SettledUsage, error)

    // Release fully refunds an open reservation (provider error, zero tokens delivered).
    Release(ctx context.Context, r Reservation) error

    // Credential resolves the provider secret for this tenant+vendor by walking the
    // tenant tree (operator-root default, BYO override — §4). The secret is materialized
    // only here, at egress, and never returned to any tenant-facing surface.
    Credential(ctx context.Context, t TenantRef, vendor string) (Credential, error)

    // EstimateMicro converts freerouter's pre-call token estimate to a reservation
    // amount using the linked pricing/catalog (so freerouter computes no prices itself).
    EstimateMicro(ctx context.Context, t TenantRef, modelID string, inputTokenEstimate int) (int64, error)

    // --- read surface for the web UI, sourced from the linked meter's store (§5) ---

    // Balance returns the tenant's nested sub-wallet balance (oracle GET /credits).
    Balance(ctx context.Context, t TenantRef) (Balance, error)
    // Generation returns per-request cost/tokens for one completion (oracle
    // GET /generation?id=). Depends on the §9.2 forge capability (per-id lookup).
    Generation(ctx context.Context, t TenantRef, generationID string) (GenerationRecord, error)
}
```

**CONTRACT-SEAM-1.** freerouter's egress path holds a `Meter` and **nothing else that touches
tenancy, balance, ledger, or provider secrets**. Every billing decision is a call on this interface.
freerouter reimplements none of the bodies.

**CONTRACT-SEAM-2.** The lifecycle is **`Reserve` → (provider stream) → `Settle` | `Release`**, and
it is in the **data path, not reported after** (`CLAUDE.md` working ruling). Rejected by
construction: any egress path that opens a provider stream before `Reserve` returns, or that returns
tokens without a matching `Settle`/`Release`. This is asserted by **C-6**.

**CONTRACT-SEAM-3.** The seam is the **only** dependency FX must satisfy. FX's job is to extract the
forge symbols in §2.2 into an importable package and wire them behind this interface. **If any §2.2
symbol cannot be extracted cleanly, that is an FX finding against this contract — the interface is
the fixed target.**

### 2.2 Symbol map — each seam method to forge's REAL code (what FX extracts)

| Seam method | Linked forge symbol(s) FX extracts | Citation | Real semantics |
|---|---|---|---|
| `Resolve` | `identity.IdentityResolver.Resolve(ctx, token) (KeyRecord, error)` | `forge:internal/identity/resolver.go:29-33` | bearer → SHA-256 → `ForgeAPIKeys` (`forge:internal/auth/store_table.go`) → `KeyRecord`. `ErrKeyNotFound`/`ErrKeyRevoked` → 401. |
| `EstimateMicro` | `handler.computeActualCost` / `estimateCost` + `billing.PricingStore` + `ratelimit.USDToMicro` | `forge:internal/handler/metering.go:17`, `forge:internal/ratelimit/counters.go:148` | catalog+pricing → USD → µUSD. freerouter computes no prices. |
| `Reserve` (budget) | `ratelimit.SpendingLimiter.PreDecrement(ctx, KeyRecord, estUSD) (resID, error)` | `forge:internal/ratelimit/spending.go:57`; `ErrBudgetExceeded` `counters.go:47` | daily/monthly spend cap on the key → 402. |
| `Reserve` (balance) | `billing.BalanceLimiter.PreDecrement(ctx, accountID, estMicro) (resID, error)` | `forge:internal/billing/balance_limiter.go:141` | resolves billing terminus up the tree (§3.1), drains the nested sub-wallet, `ErrBalanceDepleted` → 402. |
| `Reserve` → `Reservation` | `BalanceLimiter.BillingAccountID(resID)` + both resIDs | `forge:internal/billing/balance_limiter.go:630` | opaque handle carries spending resID, balance resID, resolved BillingAccountID. |
| `Settle` (debit) | `SpendingLimiter.Adjust` + `BalanceLimiter.Adjust(ctx, resID, actualMicro)` | `forge:internal/billing/balance_limiter.go:240`; `spending.go:128` | refund overestimate / charge underestimate; handles partial via delivered tokens. |
| `Settle` (record) | `meter.Meter.RecordUsage(ctx, UsageEvent)` | `forge:internal/meter/meter.go:9`; `UsageEvent` `forge:internal/meter/event.go:42` | writes the ledger/usage event, attributed to `AccountID`/`BillingAccountID`, with `CostUSD`, tokens, `is_byok`. |
| `Release` | `SpendingLimiter.Refund` + `BalanceLimiter.Refund(ctx, resID)` | `forge:internal/billing/balance_limiter.go:307`; `spending.go:182` | full restore; TOCTOU-guarded, no double-refund. |
| `Credential` | operator-root: OIDC role-ARN (Bedrock) / env keys; **BYO: NEW (§4, §9.1)** | `forge:internal/provider/converse.go:85`; `forge:cmd/forge/main.go:181-228` | operator-held today; per-tenant BYO store is a new library capability. |
| `Balance` | `billing.BalanceStore.GetBalance(ctx, accountID) (BalanceRecord, error)` | `forge:internal/billing/balance.go:59`; used by `me_balance.go:24` | per-pool µUSD sub-wallet balance. |
| `Generation` | `billing.UsageEventLister.Events()` + `UsageQuery.ByAccount` (+ **per-id filter, NEW §9.2**) | `forge:internal/billing/query.go:12,53` | in-process query over recorded events; per-generation-id lookup does not exist yet. |

**CONTRACT-SEAM-4.** The orchestration these symbols perform together is exactly what forge's own
`handleChatCompletions` + `runPreflight` do today
(`forge:internal/handler/pipeline.go:37`, `forge:internal/handler/completions.go:181-318`). **FX's
extraction target is that orchestration lifted out of the HTTP handler into a library the freerouter
egress path drives** — same reserve→settle→record spine, no HTTP, no forge server.

### 2.3 What the pivot deletes from the old contract

- **The generic-passthrough forge provider (old §9.1) is no longer a forge dependency.** freerouter
  owns provider egress; the meter never routes to a provider. The "forge must learn a parameterized
  passthrough" gap **dissolves** under library-linking — a real simplification the pivot delivers.
- **The HTTP reserve/settle endpoints** (`forge:internal/handler/billing_reserve.go`) are **not**
  used. Their *underlying methods* (`BalanceLimiter.PreDecrement/Adjust/Refund`) are exactly what the
  seam links; the REST wrappers become dead weight for freerouter's purposes (they remain forge's for
  other S2S consumers).
- **The forge↔freerouter SSE passthrough** (old CONTRACT-SLESS-5) collapses: there is **one** SSE
  relay — provider → freerouter → client — not two chained streaming functions. One cold start, not
  two.

---

## 3. D3 — Tenant resolution + the nested reserve→settle lifecycle (linked)

### 3.1 Resolution walks forge's own tree — in-process

**MIRROR:** Auth is the oracle's exactly — `Authorization: Bearer <key>` (oracle §1.1); the linked
resolver already accepts this shape. `HTTP-Referer` / `X-Title` are mirrored verbatim. A drop-in
OpenRouter client authenticates against freerouter unchanged.

**DIVERGE (the moat):**

- **CONTRACT-AUTH-1.** freerouter treats the Bearer token as **opaque** and maintains **no** key
  store, session, or tenant table. It passes the token to `Meter.Resolve`, which is the linked
  library's sole resolver of key → tenant → sub-wallet.
- **CONTRACT-AUTH-2.** Resolution yields a node in forge's **infinitely-nested tenant tree**:
  `identity.KeyRecord{AccountID, ParentAccountID, Role, DailyBudget, MonthlyBudget, AllowedModels,
  Revoked, …}` (`forge:internal/identity/identity.go:60`). Nesting is `ParentAccountID`; the debited
  balance lives in a **separate** `BalanceStore` keyed by the billing-terminus `AccountID` (per-pool
  µUSD, `forge:internal/billing/balance.go:31-56`); pricing/sovereignty/floor resolve **up the tree**
  (`account.AccountStore.ResolveBillingAccount` / `ResolveSovereigntyFloor`,
  `forge:internal/account/account.go:85-93`). **freerouter models none of it.**
- **CONTRACT-AUTH-3.** Resolution is **stateless per request** (D5): the seam re-resolves every
  request; no freerouter session exists.
- **CONTRACT-AUTH-4 (deferrable).** Sub-key provisioning (oracle `/keys`, §1.7) is a **thin call
  into the linked key store**: minting a scoped, spend-capped sub-key creates a child `KeyRecord`
  whose `ParentAccountID` is the caller's account, and may recurse. This is the D3 **moat** feature,
  **not** required by the 0.1 gate (the demo needs only *resolution* of an existing key), and may be
  **deferred out of the 0.1 build** — a conductor scheduling call, not a design change.

### 3.2 The reserve → settle lifecycle (linked library owns it; freerouter must not copy it)

**CONTRACT-EGRESS-1.** The seam's `Reserve` **pre-decrements the resolved nested sub-wallet before**
the provider stream opens; `Settle` debits the **actual** metered cost (including partial/aborted
streams); `Release` fully refunds on provider error. This lifecycle, its reservation TTL
(`billing.DefaultReservationTTL = 30m`, `forge:internal/billing/reconciler.go:20`), and its
reconciler are **entirely the linked library's**. freerouter **does not implement or mirror** them.

**CONTRACT-EGRESS-2.** If the nested sub-wallet cannot cover the reservation, `Reserve` returns the
oracle's **`402`** (mapped from `billing.ErrBalanceDepleted`, `forge:internal/billing/balance.go:11`,
or `ratelimit.ErrBudgetExceeded`). The 402 is evaluated against the **nested tenant's** sub-wallet
(billing terminus resolved up the `ParentAccountID` tree), not a single root wallet. freerouter
relays it unchanged.

**CONTRACT-EGRESS-3.** `usage.cost` and `usage.is_byok` in the response/final chunk are the linked
meter's **settled** numbers (µUSD via `ratelimit.USDToMicro`,
`forge:internal/handler/completions.go:309`), authoritative — freerouter never computes or overwrites
them (oracle §3 MOAT-DIVERGE).

**CONTRACT-EGRESS-4 (NEW in-process invariant introduced by the pivot).** Because the reconciler now
runs **inside freerouter's process** (a background sweep owned by the linked library), freerouter's
streaming request deadline **MUST stay strictly below `billing.DefaultReservationTTL`**, or the
reconciler refunds an in-flight stream's reservation and the request bills \$0
(`forge:internal/handler/sse.go:22-31` documents this exact invariant on the forge side). Pre-pivot
this coupling was "forge's alone"; the library pivot makes it a **real coupling freerouter must
honor** when it sets its stream cap. → asserted by **C-18**; flagged as a live invariant, not a
buried detail.

---

## 4. D2 — Provider-credential custody per tenant depth (linked resolution)

### 4.1 The custody rule (one mechanic, both business modes)

**CONTRACT-CRED-1.** The **leaf tenant holds no provider secret**. All upstream provider credentials
are resolved **inside `Meter.Credential`, at egress, in the operator's process**. This is what makes
§1's un-bypassability structural rather than policy-based. Grounded: forge holds provider creds
operator-side today — Bedrock via OIDC role-ARN chain (`forge:internal/provider/converse.go:85`),
OpenAI/DeepInfra/local via env (`forge:cmd/forge/main.go:181-228`).

**CONTRACT-CRED-2.** Two custody modes, one resolution mechanic:

| Mode | Where the provider key lives | Who pays the provider | Metered | `is_byok` | Spread |
|---|---|---|---|---|---|
| **operator-root (default)** | linked lib, held by the **root** operator | operator's wallet | yes | false | operator takes spread |
| **BYO-per-tenant (opt-in)** | linked lib, registered **scoped to a tenant node** | that tenant | yes | true | none |

**CONTRACT-CRED-3.** Credential *routing metadata* (vendor `base_url`, `path`, `field_map`) lives in
**freerouter's catalog**; the credential *secret* lives in the **linked library's store**. Onboarding
a vendor = emit a freerouter adapter (catalog entry); registering a provider secret is a **separate,
one-time step**. The two are orthogonal — asserted by **C-12**.

### 4.2 Depth resolution — the seam selects by tenant depth (walking forge's tree)

**CONTRACT-CRED-4.** For each egress call, `Meter.Credential(tenant, vendor)` walks the tenant tree
from the requesting `AccountID` **upward via `ParentAccountID`**: if the tenant (or a nearer
ancestor) has a **BYO** credential registered for the target vendor, the seam uses it and marks
`is_byok=true`; otherwise it falls back to the **operator-root** credential for that vendor
(`is_byok=false`). This is the **same up-the-tree traversal** the linked library already performs for
billing/sovereignty/key-prefix (`ResolveBillingAccount`, `ResolveSovereigntyFloor`, `ResolveKeyPrefix`
— `forge:internal/account/account.go:85-93`). freerouter only names the vendor.

**CONTRACT-CRED-5.** In **pure single-tenant self-host**, freerouter and the linked meter share the
one process and the self-hoster's own credential is operator-root — "zero custody" in the sense that
**no external operator** holds it. The mechanic is identical; only the trust domain collapses.

> **GROUNDED GAP (candidate item §9.1).** forge today has **no customer-supplied BYOK**: all provider
> creds are operator-held env/role-ARN, and the only per-tenant notion is an operator-provisioned AWS
> **relay role ARN** for Bedrock quota (`forge:internal/provider/converse.go:106`), **not** a
> customer-supplied Anthropic/OpenAI key. So **BYO-per-tenant is a NEW capability** the extracted
> library must gain: a **tenant-scoped provider-credential store with up-the-tree resolution**.
> **0.1 ships operator-root custody only** (`Credential` returns the operator secret, `is_byok=false`);
> the seam interface already carries BYO so no re-derivation is needed when it lands. The interface is
> implementable **today** for operator-root; BYO is designed-but-deferred, not a blocker for the seam.

---

## 5. D4 — Usage + streaming surface, sourced FROM the linked meter's store

The 0.1 gate: onboard a vendor via the skill, run a real chat **in freerouter's web chat**, tokens
land in the linked meter attributed to a tenant, **usage visible in-product**. The *minimal* surface
that requires — nothing more; the richer activity dashboard is **0.2**.

### 5.1 Streaming to the browser (MIRROR framing; provider is upstream, meter is in-line)

**CONTRACT-STREAM-1.** Browser token streaming uses the oracle's SSE verbatim: `data: {chunk}` lines,
`chunk.object = "chat.completion.chunk"` with `choices[].delta`, terminated by `data: [DONE]` (oracle
§1.2). A drop-in OpenRouter-SSE client consumes freerouter's unchanged.

**CONTRACT-STREAM-2.** freerouter's stream is a **passthrough relay of the provider's SSE**
(`serverless-hosting.md` §2, flush-after-every-event). freerouter flushes each chunk as it arrives,
holds **no** chunk state, adds no buffering. Response field-mapping is applied **per-chunk**, never by
accumulating the stream. The seam is **not** in the byte path — it is called **once at open**
(`Reserve`) and **once at close** (`Settle`/`Release`); token counts for `Settle` come from the
provider's usage/final chunk that freerouter already relays.

**CONTRACT-STREAM-3.** The final usage chunk carries the seam's authoritative settled `usage`
including `usage.cost` and `usage.is_byok` (§3.2, CONTRACT-EGRESS-3).

### 5.2 Tenant identity (MIRROR key, no session)

**CONTRACT-STREAM-4.** The browser holds a **Bearer key** = tenant identity (§3.1). There is **no**
server-side session in freerouter; the web app is a static SPA presenting the key each request (D5).

### 5.3 The live usage feed — two reads, both from the linked meter's store (no HTTP call)

**CONTRACT-USAGE-1.** "Usage visible in-product" is satisfied by exactly **two mirrored read
endpoints**, each backed by a **seam read that queries the linked meter's store in-process**
(freerouter stores nothing):

| freerouter endpoint (oracle shape) | Seam read → linked symbol | 0.1 use | Divergence |
|---|---|---|---|
| `GET /credits` (oracle §1.7) | `Meter.Balance` → `BalanceStore.GetBalance` (`forge:internal/billing/balance.go:59`) | tenant sub-wallet balance | balance is the tenant's nested per-pool µUSD sub-wallet, not one root wallet |
| `GET /generation?id=<id>` (oracle §1.6) | `Meter.Generation` → `UsageQuery` over `UsageEventLister.Events()` (`forge:internal/billing/query.go:12,53`) | per-request cost/tokens for the chat just run | sourced from a **linked in-process ledger read**, not an HTTP call and not a freerouter store |

**CONTRACT-USAGE-2.** freerouter defines **no** usage/ledger storage to back these. The seam reads
the linked meter's store and shape-translates to the oracle's JSON (translation in the proxy is
allowed; storage is not).

**CONTRACT-USAGE-3.** **Out of 0.1 scope, explicitly:** the aggregated activity/history dashboard
(oracle §2.4), auto-top-up, per-model spend rollups, org-wide feeds. These are **0.2**. → **C-15**.
**0.2 status (freerouter-20b):** the per-tenant activity LIST — `GET /usage` → seam `Meter.Usage`
(wraps `billing.UsageQuery.ByAccount`), newest-first per-request rows (id, model, tokens, cost,
timestamp) + a client-side running-spend SUM — is **landed**. Still deferred: a **lifetime/rollup
AGGREGATE** (a single `total_usage` across pages, per-model spend breakdowns, org-wide/nested
roll-down) — that wants a dedicated meterlib aggregation helper, not the list; a `total_usage`
field is NOT fabricated from a single page. See candidate item below.

> **GROUNDED GAP (candidate item §9.2).** The linked meter exposes `GetBalance` (per-pool µUSD) and
> a `UsageQuery` filterable by account/model/time/bead/session (`forge:internal/billing/query.go`),
> but **no per-generation-id lookup**, and `UsageEvent` (`forge:internal/meter/event.go:42`) carries
> **no generation-id field**. So `Meter.Generation` needs a **small new library capability**: stamp a
> generation id on the recorded event + a `ByGenerationID` filter. Until it lands, `Generation` can
> only return the tenant's most-recent event (a degraded but demo-adequate fallback). Flag before
> `ffa`.

---

## 6. D5 — Stateless serverless realization (inherited; meter linked in)

The whole contract must hold inside a **scale-to-zero FC1 streaming function**
(`serverless-hosting.md`). freerouter **inherits forge's proven pattern**; linking the meter in does
not change the hosting shape — it changes *what runs in the one binary*.

- **CONTRACT-SLESS-1.** freerouter's gateway is a single `net/http` handler on **Flex Consumption
  (FC1)**, custom handler, `enableProxyingHttpRequest: true`, catch-all `{*route}`, **anonymous**
  Azure auth (freerouter does its key handling in-handler via the seam). Never classic Y1 (buffers →
  501 on streams).
- **CONTRACT-SLESS-2.** freerouter holds **no in-process per-request state of its own** — no session,
  no key cache, no wallet, no chunk buffer. The tenant tree / balances / ledger belong to the linked
  library and are **externalized to the store the library owns** (Azure Table/Blob), exactly as forge
  externalizes them today (`serverless-hosting.md` §3). The library's state is **not** freerouter
  in-process session state.
- **CONTRACT-SLESS-3.** freerouter's **own** state is **read-only routing/catalog config** (adapters:
  vendor slug, base_url, path, field maps, model list, pricing *display*), loaded read-only at cold
  start or from an external store. It contains **no** secret and **no** tenant/wallet data.
- **CONTRACT-SLESS-4.** The relay reuses forge's SSE primitive shape: flush per `data:` event,
  `X-Accel-Buffering: no`, commit+flush headers before body, `[DONE]` sentinel, ~15 s keep-alive
  pings, `WriteTimeout=0` with an in-handler `context.WithTimeout` deadline (`serverless-hosting.md`
  §2).
- **CONTRACT-SLESS-5.** There is **one** SSE relay hop: provider → freerouter → client. The old
  chained forge↔freerouter streaming hop is withdrawn (§2.3). One cold start.
- **CONTRACT-SLESS-6.** freerouter **must not** re-implement the linked library's billing-reservation
  TTL or reconciler. But per **CONTRACT-EGRESS-4**, because that reconciler now runs *in-process*,
  freerouter's stream deadline must stay below `DefaultReservationTTL`. freerouter honors the
  invariant; it does not own it.

---

## 7. Mirror vs. diverge — the full tag table (points back to the oracle)

Everything tagged **MIRROR** is a copy of `openrouter-oracle.md` and is **not designed here**. Only
**DIVERGE** rows carry a contract ruling (cited).

| Surface | Tag | Contract ruling |
|---|---|---|
| `POST /chat/completions` request schema (OpenAI + `models`/`provider`/`transforms`/`reasoning`) | **MIRROR** | oracle §1.2 verbatim |
| Attribution headers `HTTP-Referer` / `X-Title` | **MIRROR** | oracle §1.1 |
| SSE streaming framing (`data:`, `[DONE]`) | **MIRROR** | oracle §1.2; relay = CONTRACT-STREAM-1/2 |
| **Where metering happens (in-process seam)** | **DIVERGE** | **D1** — CONTRACT-SEAM-1..4, CONTRACT-EGRESS-1..4 |
| `usage.cost` + `usage.is_byok` | **DIVERGE** | seam-settled — CONTRACT-EGRESS-3 |
| `402 insufficient credits` | **DIVERGE** | nested sub-wallet — CONTRACT-EGRESS-2 |
| `Authorization: Bearer` auth | **MIRROR** shape / **DIVERGE** resolution | D3 — CONTRACT-AUTH-1..4 |
| `/keys` provisioning API | **DIVERGE (deferrable)** | recursive sub-wallets — CONTRACT-AUTH-4 |
| `include_byok_in_limit` / `byok_usage` custody | **DIVERGE** | D2 — CONTRACT-CRED-1..5 |
| `GET /models` schema + `author/slug` ids + variant suffixes | **MIRROR** | oracle §1.3; catalog fed by adapters |
| Per-model `pricing` object | **MIRROR** shape / **DIVERGE** source | operator spread over the linked meter's unit cost — CONTRACT-CRED-3 |
| `provider` routing object | **MIRROR** | oracle §1.4; routing is freerouter's core |
| Auto Router | **MIRROR** (later) | not 0.1 |
| `GET /generation?id=` | **DIVERGE** | seam read of the linked ledger — CONTRACT-USAGE-1 |
| `GET /credits`, `GET /key` | **DIVERGE** | seam `Balance` read — CONTRACT-USAGE-1 |
| Data-policy fields (`data_collection`, `zdr`) | **MIRROR** | oracle §1.4; registry supplies policy |
| Model catalog / detail / Chat-Playground screens | **MIRROR** | oracle §2.1–2.3 |
| `GET /usage` activity list + dashboard | **DIVERGE (0.2, landed freerouter-20b)** | seam `Usage` LIST read of the linked ledger, per-tenant — CONTRACT-USAGE-3 |
| Credits/wallet + top-up | **DIVERGE (0.2/0.3)** | nested sub-wallet; Stripe-specific = SKIP |
| App-attribution leaderboard, hosted discover ranking | **SKIP** | oracle §3 |

---

## 8. Conformance assertions (executable by the child conformance suite)

Each is phrased so the child suite (`freerouter-2a5`/`4bf`/`4c2`/`ffa`) can assert it against a
**live freerouter with the meter linked in-process**. IDs are stable references.

**Auth / tenancy (D3)**
- **C-1.** A request with a valid Bearer key succeeds; `Meter.Resolve` returns a `TenantRef`.
  freerouter stores no key (assert: freerouter package declares no key/tenant/session table type).
- **C-2.** An invalid/absent/revoked key is rejected by the **linked resolver** (401-class error from
  `Resolve`), surfaced unchanged — freerouter did not adjudicate it with any local table.
- **C-3.** Two keys resolving to two `AccountID`s debit two different nested sub-wallets for the same
  request body (assert on the linked meter's store deltas), with no freerouter-side tenant record.
- **C-4.** *(Deferrable, CONTRACT-AUTH-4.)* Minting a sub-key via `/keys` creates a `KeyRecord` whose
  `ParentAccountID` is the caller's account, and can recurse one level deeper.

**Metered egress / un-bypassability (D1)**
- **C-5.** For any completed chat, a `meter.UsageEvent` is recorded in the linked store attributed to
  the request's `AccountID`; its token/cost counts equal the response `usage` block (same number).
- **C-6.** freerouter exposes **no** egress path that returns provider tokens without a preceding
  `Reserve` and a matching `Settle`/`Release` (assert: with a `Meter` test-double whose `Reserve`
  fails, freerouter produces no completion — the egress path structurally calls `Reserve` first).
- **C-7.** With the tenant sub-wallet below the reservation, `Reserve` returns the 402-class error;
  it is relayed unchanged and **no tokens stream**.
- **C-8.** The leaf holds no provider secret: assert freerouter's config/store contains no upstream
  provider credential; the only place a secret materializes is inside the linked `Credential` call.
- **C-9.** A partial/aborted stream still produces a `Settle` for the tokens delivered (assert the
  recorded event + sub-wallet debit reflect the partial usage), driven through freerouter's relay.

**Credential custody (D2)**
- **C-10.** With only an operator-root credential registered for vendor V, a leaf tenant's call to V
  resolves the operator key via `Credential` and settles `is_byok=false`. *(0.1-shippable today.)*
- **C-11.** *(Depends on §9.1 BYOK.)* With a BYO credential registered to tenant T for vendor V, T's
  call uses the BYO credential and reports `is_byok=true`; a sibling tenant without BYO still resolves
  operator-root via the same up-tree walk.
- **C-19.** *(Depends on §9.1 BYOK — closes the D2 hole in BYO mode.)* A tenant that registered a BYO
  credential **cannot read it back** or obtain an egress-capable form of it: the secret is write-only
  from the tenant's side and resolvable **only inside `Credential` at egress**. Assert that no
  freerouter or seam read method returns the registered BYO secret.
- **C-12.** Onboarding a new vendor (emit adapter → catalog entry) makes it routable **without any
  change to the linked library** (assert catalog-add and credential-register are independent
  operations; the meter carries no per-vendor code).

**Usage + streaming surface (D4)**
- **C-13.** A streamed completion delivers OpenAI-shaped `chat.completion.chunk` SSE ending in
  `[DONE]`; the final chunk's `usage` equals `Meter.Generation(id)` for that id.
- **C-14.** `GET /generation?id=` and `GET /credits` return the oracle JSON shape and are backed by
  **seam reads of the linked store** (assert freerouter has no local table; values change only when
  the linked meter's store does).
- **C-15.** In 0.1 freerouter exposed **no** activity-history/aggregation read. **0.2 (freerouter-20b)**
  adds **exactly one** sanctioned history read — `GET /usage` → seam `Meter.Usage`, a per-tenant
  generation LIST over the linked ledger (`billing.UsageQuery.ByAccount`), newest-first. The seam
  method set is still asserted EXACTLY (conformance C-15 test), so any further creep — a rollup /
  per-model-spend / cross-tenant aggregate — still fails the gate; those stay forge's.

**Serverless / stateless (D5)**
- **C-16.** The gateway streams end-to-end on FC1 (not Y1); a streamed response is delivered
  incrementally (first byte well before last), proving no whole-response buffering.
- **C-17.** Two consecutive requests to a cold (scaled-to-zero) instance succeed identically — no
  freerouter in-process state carried between them beyond read-only catalog config (the linked
  meter's state lives in its external store, not in freerouter session memory).
- **C-18.** freerouter declares **no** reservation-TTL/reconciler logic of its own; the TTL invariant
  and reconciler are the **linked library's** (`billing.DefaultReservationTTL`,
  `forge:internal/billing/reconciler.go`). **And** freerouter's configured streaming deadline is
  strictly less than `DefaultReservationTTL` (CONTRACT-EGRESS-4) — assert the numeric inequality.

**Supply-side boundary (S-* — 0.3, `two-sided-supply.md` §5/§6)**

The two-sided marketplace adds a **supply-side** conformance gate alongside these C-* assertions,
tracked as `S-1..S-6` and executed by `internal/conformance/supply_test.go` (`TestS0N_*`) against
the real onboarding gate + descriptor store + accrual + provider-gated auth over the linked
in-process meter. The `S-*` IDs and their full statements live in `two-sided-supply.md` §5 (the
landed-suite table there maps each `TestS0N_*` to the invariant it proves). In brief: **S-1** a
descriptor is a pure translator (no metering/tenant field); **S-2** only validated+probed
descriptors go live; **S-3** the descriptor generator (Claude) never receives the provider secret;
**S-4** onboarded egress routes through the seam (one metered event, no seam-skip); **S-5** provider
earning accrual is exact and non-disbursing (no payout path exists); **S-6** onboarding is
provider-gated and providers are isolated in the shared catalog.

---

## 9. Open questions & out-of-scope (candidate rd items — flagged, not side-fixed)

1. **Extract forge's metering core into an importable package (the FX item this contract gates).**
   FX must lift the reserve→settle→record spine
   (`SpendingLimiter`/`BalanceLimiter`/`meter.Meter`/`account.AccountStore`/`identity.IdentityResolver`
   + pricing) out of the HTTP handler into a library behind the §2.1 seam, **without a running forge
   server**. Open sub-question the operator flagged (`design.md` §4): **how much of that extraction
   lands in 0.1 vs later** — an operator-owned sequencing call, not a design change. The seam is the
   fixed target regardless of sequencing.
2. **NEW library capability: tenant-scoped BYOK credential store with up-the-tree resolution**
   (CONTRACT-CRED-4). Does not exist in forge today (§4.2 gap). **0.1 ships operator-root only**;
   BYO is designed here and deferred. → candidate item against the extracted library.
3. **NEW library capability: per-generation-id usage read** (§5.3 gap) — stamp a generation id on
   `UsageEvent` + a `ByGenerationID` filter, so `Meter.Generation` is exact rather than
   most-recent-event fallback. → candidate item.
4. **Non-OpenAI-compatible vendors** are out of 0.1. A translation shim's home (freerouter adapter)
   is a real design question → candidate item, post-0.1.
5. **In-process reconciler ↔ stream-deadline coupling** (CONTRACT-EGRESS-4) is a genuinely new
   invariant the pivot introduces (the reconciler now runs in freerouter's process). Needs a test
   pinning `streamMaxDuration < DefaultReservationTTL` in freerouter's own config. → folded into C-18;
   note if the extracted library exposes the TTL as a tunable.

---

## 10. Provenance — what survived the pivot, what was re-derived

This document is the re-derivation of a prior draft written against forge-as-a-called-service. For
the record of what changed:

### 10.1 Survived (reused verbatim or near-verbatim)
- **The un-bypassability *argument*.** Custody (leaf holds no provider secret) + "the leaf can only
  egress through the operator's binary" is unchanged; only its *mechanism* moved from network-topology
  to single-process linkage. The **honest-operator threat model** (leaf untrusted, operator trusted)
  is identical (§1 threat box).
- **MIRROR/DIVERGE tagging** against the oracle (§7) and the **grounded forge-code citations** — the
  same real symbols, now cited as *what FX extracts* rather than *what freerouter calls*.
- **The C-\* conformance structure** (§8), re-pointed at the in-process seam.
- **The two grounded gaps** (BYOK, per-generation usage read) — both still real; the pivot did not
  invent forge capabilities.

### 10.2 Re-derived (withdrawn mechanics replaced)
- **Call direction / "where the provider call physically happens"** — withdrawn. freerouter owns
  provider egress; the meter is a linked function call in that path. The old A/B fork
  (forge-as-proxy vs forge-as-meter-over-HTTP) is moot — both assumed a *called* forge.
- **HTTP reserve/settle to a running forge** — replaced by direct method links
  (`BalanceLimiter.PreDecrement/Adjust/Refund`). The REST wrappers are unused by freerouter.
- **Chained SSE passthrough (forge↔freerouter)** — replaced by a single provider→freerouter→client
  relay; one cold start (§2.3, CONTRACT-SLESS-5).
- **The generic-passthrough forge dependency (old §9.1a)** — **dissolved**: with freerouter owning
  egress, the meter never routes to a provider, so forge needs no per-vendor passthrough. A net
  simplification.

### 10.3 New under the pivot
- **CONTRACT-EGRESS-4 / C-18 numeric coupling:** the reconciler runs in-process now, so freerouter's
  stream deadline must sit below `DefaultReservationTTL` — a real invariant that did not exist when
  "freerouter had no billing of its own."
- **The seam interface itself (§2.1)** as the single, fixed integration target FX implements.
</content>
