# freerouter — release roadmap

> **Status: PROPOSED — awaiting operator sign-off** (milestone scope is operator-reserved). This is
> the plan artifact the conductor executes against; ground truth (`rd list --json` + green main +
> demo e2e) decides whether a gate is actually met. Re-derive status every tick; do not cache it here
> beyond the `GENERATED` block that `reconcile.py` will own.
>
> **METERING NOTE (2026-08-21 subsumption):** metering was subsumed into freerouter's in-repo
> `metering/` library and the external forge dependency was severed. Read every "meters into forge",
> "forge's ledger", "forge's linked ledger", and "into the ledger" reference below as the **in-repo
> metering ledger**. The `1.0 forge minimized` theme is now largely realized by that subsumption;
> what remains there is forge's own repo direction (converging toward the "forge 2.0" metering
> library `metering/` seeds), operator-reserved to reconcile with the forge repo.

## Design principle — breadth is delivered by onboarding-ease, not by a milestone

OpenRouter's daily value is **breadth**: one API across a huge fleet of inference vendors, maintained
by a team hand-integrating each one. forge is deliberately narrow — it's a meter, not a vendor farm.
freerouter's differentiated answer is **not** "pre-integrate N hundred vendors"; it is **"onboard any
vendor in minutes, agent-driven."** Adding a provider is a bounded task a **Claude skill** completes
from that vendor's published API surface: it emits a normalized adapter + config entry + a conformance
test that proves a real chat routes through it and meters into forge. Breadth then compounds on demand
and is hoistable (every operator grows their own catalog the same way) — it is a *property of the
onboarding mechanic*, not a roadmap line to grind. The product claim is "onboard any vendor in
minutes," and 0.1 exists to prove that claim, not just to move one token into the ledger.

## Design principle — a TWO-SIDED marketplace; onboarding is a PRODUCT feature, Claude-driven at runtime

OpenRouter is **two-sided**: consumers buy inference, and **providers sell through it**. freerouter
must have both sides. The 0.1 onboarding skill proved the *mechanic* (agent-generated adapters), but
run by *us* at build time. The product generalizes it two ways (operator directive 2026-08-21):
1. **Supply side is first-class.** A provider is a marketplace participant that **lists and sells** its
   inference; the operator takes a spread; the provider gets **paid out**. This is what makes freerouter
   a marketplace, not just a gateway.
2. **Onboarding is a runtime PRODUCT feature, not only a dev skill.** A provider self-serves onboarding
   *in the app*: it submits its OpenAI-compatible API surface, and freerouter **drives Claude
   externally at runtime** (the platform calls the Claude API to generate + validate the adapter and
   register it dynamically) — **the provider deploys nothing, touches no code, runs no skill locally.**
   The `.claude/skills/onboard-vendor` mechanic becomes a service the product invokes on the provider's
   behalf. Same guarantees as the dev path: emitted adapter is a pure translator, mirrors the oracle,
   routes egress through the seam, ships with a passing conformance test before it goes live.

This is the moat compounding: breadth is not our integration cost, it is a *self-serve supply funnel*.

## Design principle — the web UI is first-class from 0.1, never stapled on

The product surface is a **first-class web UI, designed into the system from 0.1 — not deferred to a
later "UX" milestone and not bolted onto a headless core.** A core shaped only for a headless API is
the wrong shape for the product: the UI's needs (token streaming to a browser, tenant/session
identity, a live usage/metering feed, catalog model) are **contract inputs from the start**, so they
are settled in `831`/`ffa`, not retrofitted. Consequences: (1) a **web-app foundation** (app shell,
auth/session, tenant context, streaming, design system) is an **early 0.1 outcome**, parallel to
Contract and Core; (2) **no milestone ships headless** — each ships its UI slice as part of the
vertical slice; (3) **every milestone gate is a browser demo**, starting with 0.1. The Web lane runs
from 0.1 alongside the serial contract spine.

## Design principle — OpenRouter is the oracle for API + UX

OpenRouter is a live, market-validated implementation of the exact surface we're building: an
OpenAI-compatible API with provider-routing extensions, a model catalog, a chat playground, wallet /
credits, usage/activity, and key management. **We do not design that surface from first principles —
we mirror the oracle.** The default answer to "what shape should this endpoint / screen / schema
take?" is **"what does OpenRouter do?"**, and we diverge **only** where the moat forces it. Two
payoffs: (1) **drop-in compatibility** — an existing OpenRouter client works against freerouter
unchanged, so adoption is free; (2) the genuine design surface **collapses to the moat deltas** —
un-bypassable metering egress through forge, recursive/nested tenant sub-wallets, agent-driven vendor
onboarding, BYO-keys-per-tenant custody, and hoistable roots. Everything *else* is a copy, not a
decision. This is also the sharpest leash on invented surface: if OpenRouter doesn't have it and the
moat doesn't demand it, we don't build it. Capture lives in `docs/design/openrouter-oracle.md`
(mirror-vs-moat-diverge tagged); build every lane against it.

## Design principle — serverless/stateless, scale-to-zero (Azure Functions first, host-portable)

freerouter **runs well on a wide range of hosts and cannot constrain users to any one** — Azure
Functions and AWS Lambda (serverless) *and* containers / k8s / VMs / local all first-class — **while
the serverless-optimized path on Azure/AWS is never nerfed** by that breadth. The mechanism that
delivers both at once is a **portable `http.Handler` core + thin per-host adapters**: the gateway is
one standard Go `net/http` handler (so every plain-server host is the trivial default), and each
serverless host gets a *thin adapter at the edge* that preserves its native optimization — streaming
and **scale-to-zero** (a self-operator pays nothing idle, so hosting a marketplace is near-free). The
common seam must not flatten to a lowest-common-denominator that loses a host's streaming or
scale-to-zero.

Constraints, treated as invariants: **no in-process state** (state lives in forge or an external
store — freerouter keeps none anyway, and not even a local session store: auth is
stateless/token-based); **cold-start-friendly** (fast init, small binary — reinforces the Go gateway
+ a static SPA frontend served from storage/CDN); **streaming passes through freerouter *and* forge's
meter without buffering the whole response or holding state between chunks**.

**forge already solved serverless/streaming — inherit it, do not re-solve it.** The Azure pattern is
captured verbatim in `docs/design/serverless-hosting.md`; peers reuse it and spend **zero** extra
agent budget re-researching serverless. The only genuinely new work is the **host-adapter seam** and
the adapters forge didn't build (notably AWS Lambda `RESPONSE_STREAM`, `freerouter-2cb`) — and those
slot into the seam without touching the core.

**Load-bearing lesson from forge (do not relearn it the hard way):** streaming works on Azure
Functions **only on the Flex Consumption (FC1) plan** — classic Y1 Consumption buffers the full
response and returns 501 on streaming. The proven shape is: FC1 + a Go custom handler + `host.json`
`enableProxyingHttpRequest: true` + a catch-all `{*route}` + an SSE writer that flushes per `data:`
event with `X-Accel-Buffering: no`, `WriteTimeout=0`, in-handler deadlines, and ~15s keep-alive pings
(Azure idles out ~230s). State externalized (forge / Table Storage), no `alwaysReady` → true
scale-to-zero. **Known portability gap:** forge has *no* AWS Lambda streaming handler; Lambda
response-streaming (Function-URL `RESPONSE_STREAM`) is unproven and **out of 0.1 scope** — tracked
separately (`rd`), Azure/local are the proven 0.1 hosts.

## The ladder (0.1 → 1.0)

Each milestone maps onto the locked epic `freerouter-4cd` and the seed outcome tree. Themes are
one-line; the gate is the demo that proves the theme end-to-end (nothing mocked).

| Rel | Theme | Gate (the demo that must pass) | Seed lane(s) | Operator-reserved? |
|---|---|---|---|---|
| **0.1** ✅ | **onboarding dogfood** — SHIPPED `v0.1.0` (2026-08-21) | **DONE (proven in-browser):** a vendor onboarded via the skill → web chat routes through it → tokens land in forge's linked ledger, un-bypassably → usage visible. All 14 outcomes merged; conformance-gated. | `831`/`ffa`/`4c2`/`4bf`/`1e4`/`a7e`/`569` (all done) | no (internal) |
| **0.2** | **marketplace self-serve (demand side)** | On the 0.1 web foundation: a new tenant self-serves — signup, wallet top-up (test funds), browse the catalog, run a chat, watch usage draw the wallet down in a richer dashboard. | Marketplace-UX `52c` | no |
| **0.3** | **two-sided: provider self-serve onboarding-as-a-PRODUCT (supply side)** | A third-party **provider** self-serves through the product: submits its OpenAI-compatible API surface in-app, and freerouter — **driving Claude at RUNTIME, externally (the provider deploys NOTHING)** — generates + registers its adapter, its models list in the catalog **for sale**, with a provider account + list-pricing. Generalizes the a7e dev-skill into a runtime onboarding service. Gate: a provider onboards itself end-to-end in a browser, no operator/code action, and a consumer chat routes through the freshly self-listed vendor into the ledger. | NEW supply-side epic (below) + `a7e` mechanic | no |
| **0.4** | **billing + payout live (two-sided money)** | Real payment → wallet credit → metered spend (demand), AND provider **payout** ← the operator's spread (supply), reconciled in forge's ledger. | Billing `4af` + payout | **yes** — payment/payout go-live reserved |
| **0.5** | **hoistable self-host GA** | A third party runs the hoistable recipe on a clean box, stands up their own root marketplace, and the self-grade suite passes. | Distribution `c2f` | no (prod deploy of *ours* stays reserved) |
| **0.6** | **cutover** | EAF and mallcop-pro run against freerouter+forge with their own paths removed; both green. | Cutover `dcc`, `19b` | no |
| **1.0** | **forge minimized** | Inference/routing/UX lives in freerouter; forge is tenancy+metering+the OpenAI meter sheath, nothing more. | Minimize-forge `004` | no |

**Ordering constraints (hard):** Contract `831` is the serial spine — it gates `ffa`, and
`ffa` gates everything downstream. Billing `4af` may build behind a flag before 0.3 but does not
*go live* until the operator's payment gate clears. Cutover `0.5` gates on 0.4 GA. `1.0` gates on
`0.5`.

## Point-release train (the `0.x-N` cadence)

Version is single-sourced from one identity/version file (established in the first Core outcome —
never a literal in scripts). Machinery, built early as its own outcome, mirrors `projects/vms`:

- **cut-release.sh** — clean checksummed artifact from `git archive` in `/tmp` (never the working
  tree); emits `SHA256SUMS` + machine-readable manifest; reads version from the identity file;
  reproducible (`SOURCE_DATE_EPOCH` = cut-commit timestamp).
- **gen_release_notes.py** — notes from `git log <prev-tag>..<ref>`; previous release = highest
  release-shaped tag that is a strict ancestor of `ref`; supports the `-N` point-release suffix so
  chained maintenance releases don't re-list shipped commits; no wall-clock content.
- **reconcile.py** — derives roadmap status from one `rd list --json` snapshot (`rel-0.x` labels +
  gate-epic rollups); idempotent `--check` drift gate; writes the `GENERATED` block below.

**Cadence & gates:**
- **Point releases (`0.x-N`)** cut **autonomously** as maintenance/fixes land through the machinery,
  whenever main is green — standing conductor authority.
- **Feature milestones (0.2+)** gate on: the feature landing + green main + that milestone's demo
  e2e passing.
- **Operator-reserved** (never cut autonomously): publishing a release to any public remote, wiring
  payment (0.3), and prod deployment. Build up to these behind flags; do not execute the irreversible
  step without an explicit go.

## Open questions folded from design.md §6 (resolve before the gated milestone, not now)

- **The load-bearing 0.1 question:** what is the *minimal* forge↔freerouter contract that makes
  provider onboarding a bounded, agent-completable task against a normalized adapter interface **while
  keeping metering un-bypassable** — given the adapter talks to an arbitrary vendor? Where does the
  vendor call physically happen (freerouter routes but egress goes through forge's meter), and where
  do credentials live at each tenant depth (operator-root default, BYO-per-tenant opt-in)? →
  **resolve inside `831` via a tightly-chartered `/adversarial-design`** before the contract hardens.
  Charter caps scope hard: minimal contract only, no invented surface, no hardening beyond a
  cooperative-but-untrusted leaf tenant + honest operator; optimize for onboarding ease among designs
  that keep metering un-bypassable. **Baseline = the OpenRouter oracle: everything the oracle already
  answers is a copy, NOT in scope for design — the charter designs only the moat deltas the oracle
  can't do** (metering egress, nested sub-wallets, agent-onboarding, BYO-key custody, hoistable). The
  contract must also expose what a first-class web UI needs — browser token streaming, tenant/session
  identity, a live usage feed — but enumerate **only** the minimal surface the 0.1 browser demo
  requires; no speculative UI surface. Blocks 0.1.
- First-UX surface set (signup / top-up / catalog / dashboard — catalog is populated by whatever the
  onboarding skill has added) → scoped inside 0.2 planning.
- Payment processor for operated mode (inherit mallcop-pro's Polar or reconsider) → operator call at
  the 0.3 gate.
- Conformance-test shape for the contract → delivered as part of `831`.
- "Minimize forge" file-by-file cut list → scoped inside 1.0 planning, after cutover proves the
  consumption path.

<!-- GENERATED:reconcile — reconcile.py owns everything below this line; do not hand-edit -->

## Live status — generated from rd

> Reconciled from rd (source of truth) by `scripts/release/reconcile.py`. Milestones are the `rel-0.x` labels; workstreams are the seed-lane gate epics rolled up over their descendants. No wall-clock content here — the only thing that changes this block is a change in rd. Re-derive any line from `rd show <id>` before acting on it.

### Milestone ladder

| Milestone | Theme | Status | Done | Open | Blocked | Signal |
|---|---|---|---:|---:|---:|---:|
| **0.1** | onboarding dogfood — a vendor is onboarded via the skill, a real chat routes through it, tokens land in forge attributed to a tenant. | in progress | 14 | 1 | 0 | 93% |
| **0.2** | marketplace self-serve — signup, wallet top-up, browse catalog, run a chat, watch usage draw the wallet down. | planned | 0 | 0 | 0 | — |
| **0.3** | billing live — real payment -> wallet credit -> metered spend, reconciled in forge. | planned | 0 | 0 | 0 | — |
| **0.4** | hoistable self-host GA — a third party stands up their own root marketplace; the self-grade suite passes. | planned | 0 | 0 | 0 | — |
| **0.5** | cutover — EAF and mallcop-pro run against freerouter+forge with their own paths removed. | planned | 0 | 0 | 0 | — |
| **1.0** | forge minimized — inference/routing/UX lives in freerouter; forge is tenancy+metering+the OpenAI meter sheath. | planned | 0 | 0 | 0 | — |

### Seed-lane gate epics (rollups)

| Workstream | Epic | Lands by | Status | Done/Total | Blocked |
|---|---|---|---|---:|---:|
| Contract (serial spine) | `freerouter-831` | 0.1 | done | 0/0 | 0 |
| Core / routing | `freerouter-ffa` | 0.1 | done | 0/0 | 0 |
| Web foundation | `freerouter-4bf` | 0.1 | done | 0/0 | 0 |
| Marketplace-UX | `freerouter-52c` | 0.2 | planned | 0/0 | 0 |
| Billing | `freerouter-4af` | 0.3 | blocked | 0/0 | 0 |
| Distribution (hoistable) | `freerouter-c2f` | 0.4 | planned | 0/0 | 0 |
| Cutover: EAF consume | `freerouter-dcc` | 0.5 | planned | 0/0 | 0 |
| Cutover: mallcop skin | `freerouter-19b` | 0.5 | blocked | 0/0 | 0 |
| Minimize forge | `freerouter-004` | 1.0 | blocked | 0/0 | 0 |

### Per-milestone items (rd)

**0.1** — rel-0.1 (14/15 done)

- `freerouter-1e4` [done] browser chat surface + live usage view (reads forge ledger)
- `freerouter-2a5` [done] forge<->freerouter conformance suite passes against live forge
- `freerouter-4bf` [done] web-app foundation: shell + tenant auth/session + tenant-context + streaming
- `freerouter-4c2` [done] normalized provider-adapter contract + one reference adapter
- `freerouter-569` [done] 0.1 dogfood e2e (browser): skill-onboard -> chat -> forge ledger -> usage visible
- `freerouter-5b3` [done] forge metering-library slice extracted + freerouter links it in-process
- `freerouter-753` [done] Conformance HTTP-surface halves (C-6/C-13/C-14 + C-16) after routing un-stubs egress
- `freerouter-830` [done] Browser e2e harness: Playwright sign-in->stream against the web shell
- `freerouter-831` [done] freerouter meter-seam spec (in-process linked forge meter)
- `freerouter-8de` [done] forge dev instance + provisioned tenant reachable for ground-source metering
- `freerouter-a7e` [done] vendor onboarding skill emits a working adapter from a vendor's API surface
- `freerouter-bb6` [inbox] rel-0.1: onboarding dogfood
- `freerouter-e23` [done] freerouter test fixture over the linked in-memory meter (meterlib.Dev)
- `freerouter-ebc` [done] freerouter repo is a booting skeleton in the chosen stack (foundation)
- `freerouter-ffa` [done] freerouter routes /chat/completions to a provider; tokens land in forge's ledger un-bypassably

### rd-labeling gaps (fix these to keep the source accurate)

Gate epics the generated view could not place from rd alone (band below is editorial, from `GATE_EPICS` in the script):

- `freerouter-52c` — Marketplace-UX (editorial band 0.2): no rel-* label
- `freerouter-4af` — Billing (editorial band 0.3): no rel-* label
- `freerouter-c2f` — Distribution (hoistable) (editorial band 0.4): no rel-* label
- `freerouter-dcc` — Cutover: EAF consume (editorial band 0.5): no rel-* label
- `freerouter-19b` — Cutover: mallcop skin (editorial band 0.5): no rel-* label
- `freerouter-004` — Minimize forge (editorial band 1.0): no rel-* label

- Non-epic items with no `rel-*` label: **16** (label them to make rd authoritative for their milestone).

<!-- /GENERATED -->
