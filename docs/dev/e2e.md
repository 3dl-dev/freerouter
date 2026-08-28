# freerouter — browser e2e harness

> Reference for `freerouter-830`. This is the **reusable browser e2e slice** (Bearer sign-in →
> tenant context → authenticated tenant-context SSE stream) that the 0.1 e2e gate
> (`freerouter-569`) extends with the chat + onboarding flow. Real browser + real gateway + real
> seeded linked meter; **nothing is mocked at the auth/stream boundary** (conductor invariant:
> ground-source testing).

## THE 0.1 CUT-GATE DEMO (`freerouter-569`)

`web/e2e/dogfood-chat.spec.ts` **IS the 0.1 gate demo**, automated end-to-end in a real browser.
Green here + green main ⇒ 0.1 is cuttable (internal). A single browser test performs the full
dogfood against the harness below:

1. **Onboarding / sign-in** — sign in with the seeded key; the gateway resolves it *through the
   linked meter* into the nested tenant context (`op-root → team-a → dev-1`). freerouter stores
   no key.
2. **Chat through the skill-onboarded adapter** — the Chat playground's model picker is populated
   FROM the gateway catalog (`GET /models`), which serves the model the **onboarded Groq adapter**
   (`.claude/skills/onboard-vendor` → `internal/adapter/groq`) discovered. The auto-selected model
   is `groq/llama-3.3-70b-versatile` — proving the chat routes through that adapter. Submitting a
   prompt streams the reply token-by-token: groq adapter → **local mock upstream** → metered
   un-bypassably through the forge seam.
3. **Ledger** — the streamed completion is Reserved/Settled/recorded in the tenant's forge
   sub-wallet at egress; no token leaves un-metered.
4. **Usage** — the Usage view shows THIS request's metered cost (read back via `GET /generation`,
   `$0.000012` = 11 prompt × $0.59/MTok + 7 completion × $0.79/MTok) and the debited wallet
   balance (`GET /credits`, `$5.000000 → $4.999988`). Every number comes FROM the linked ledger.

The **only** mock is the provider *upstream* — the vendor a real Groq would be (`cmd/e2egateway/
vendor.go`, a loopback Groq-wire server: OpenAI-list `/models` discovery + `/chat/completions` SSE
with a terminal usage chunk). Nothing is mocked at the meter boundary: the linked forge meter
(`meterlib.NewInMemoryDev`) prices, reserves, settles, and records every completion. The operator
credential materializes only at egress and rides out to the mock vendor.

`cmd/e2egateway` builds a real `*catalog.Catalog`, registers the onboarded Groq adapter against
that mock upstream, and registers the operator credential + list price on the linked meter — the
entire "add a vendor" surface (DATA + one `Register` line). It stays **test-only** (never wired
into `cmd/freerouter`).

## THE 0.3 GATE DEMO (`freerouter-df8`)

`web/e2e/provider-onboard.spec.ts` **IS the 0.3 gate demo**, automated end-to-end in a real
browser. It proves the supply-side moat delta the OpenRouter oracle has no mirror for: a provider
**self-onboards a new vendor entirely in the browser — no operator, no code, no redeploy** — and a
consumer then chats through that freshly self-listed vendor into the linked ledger. A single test:

1. **Provider sign-in** — sign in as a **provider-flagged** forge tenant (`provider-acme-e2e`, the
   account-namespace marker per `provision.ProviderAccountPrefix`) and open the in-app **Provider**
   tab (`web/src/App.tsx` `ProviderOnboard`).
2. **Onboard** — submit the vendor's OpenAI-compatible API surface (docs/base URL, scheme, key_env,
   the probe secret) to `POST /api/v1/providers/onboard`. The gateway runs the **REAL** runtime
   onboarding service (`internal/onboardsvc`): generate a descriptor → **gate** it (structural
   `Validate` → live probe over real HTTP → a **real seam-metering proof** debiting a funded probe
   tenant on the linked SQLite ledger) → **persist** it to the durable descstore. The UI shows the
   vendor **listed live** with its model — `generated → gated → listed`, nothing operator/code.
3. **Consumer chat** — a fresh, self-provisioned, funded consumer selects the freshly self-listed
   model (`acme/acme-fast-1`) and chats. The reply streams the self-onboard upstream's exact
   content, and the settled cost (`10 prompt × $1/MTok + 5 completion × $2/MTok = $0.000020`) debits
   the consumer's **own** sub-wallet (`$5.000000 → $4.999980`). Every number comes FROM forge.

Only **two** things are stand-ins, exactly as the always-green Go proof
(`internal/onboardsvc/service_test.go`) establishes — the gate, seam proof, and durable persistence
are all real:

- the **descriptor generator** — a deterministic `fakeGenerator` (`cmd/e2egateway/onboard.go`) so
  the flow needs **no Claude key**, and
- the **vendor upstream** — a second local mock (`newMockVendorWith`) the generated descriptor
  points at.

**Harness affordance (documented, not a second onboarding path):** in production a runtime-onboarded
vendor becomes routable at the **next cold start** (the catalog is read-only after boot,
`internal/gateway/gateway.go` `loadDurableDescriptors`). The harness reproduces that load *in
process* — on a successful onboard it re-reads the descriptor store and registers the gated
descriptor into the same live `*catalog.Catalog` — so the consumer chat that immediately follows
routes through the vendor within one browser session. The operator credential + list price were
already staged onto the linked meter by the gate's stager.

> **The FULLY-real gate — real Claude descriptor generation — additionally needs `freerouter-f28`**
> (a live `ANTHROPIC_API_KEY`, operator-gated). This e2e deliberately uses the deterministic fake
> generator so it runs keyless in CI; `f28` swaps the fake for `onboardsvc.NewClaudeGenerator` and is
> the only remaining stand-in to retire.

## What it does

A real headless Chromium (Playwright) drives the built SPA against a real gateway that is wired to
a **seeded, in-memory, in-process LINKED forge meter** (`meterlib.NewInMemoryDev`):

1. loads the SPA and confirms `/health` (gateway reachable),
2. signs in with the seeded Bearer key and asserts it resolves — **through the linked meter** — to
   the nested tenant `dev-1` / parent `team-a` (freerouter stores no key table; contract C-1),
3. opens the authenticated `/api/v1/session/stream` SSE panel and asserts tenant-context frames
   (`freerouter.session`, `dev-1/team-a`, `#0..#2`) arrive and the stream terminates,
4. asserts an unminted key is rejected by the **linked resolver**, not a local table (C-2).

## Layout

| Piece | Path | Role |
|---|---|---|
| Seeded single-origin server | `cmd/e2egateway/main.go` | boots `core.NewHandler(Config{Meter, Catalog})` over a seeded `op-root → team-a → dev-1` tree (same seed as `internal/core/auth_test.go`), wires a real catalog with the onboarded Groq adapter, **and** serves the built SPA (`web/dist`) from one listener — so the browser makes plain relative fetches, no CORS/proxy |
| Mock Groq upstream | `cmd/e2egateway/vendor.go` | loopback Groq-wire server (OpenAI-list `/models` + `/chat/completions` SSE with terminal usage chunk) the onboarded adapter egresses to — the vendor stand-in; **not** the meter |
| Playwright config | `web/playwright.config.ts` | `webServer` builds+runs `cmd/e2egateway` and waits on `/health`; `baseURL` points at it |
| Sign-in → stream slice | `web/e2e/signin-stream.spec.ts` | the reusable auth+stream slice, plus inline **WHERE 569 PLUGS IN** notes |
| **The 0.1 gate demo** | `web/e2e/dogfood-chat.spec.ts` | onboarding → onboarded-adapter chat → forge ledger → usage visible, end-to-end |
| Runtime onboarding wiring | `cmd/e2egateway/onboard.go` | mounts the REAL `POST /api/v1/providers/onboard` with a **deterministic fake generator** + a second mock upstream (the only stand-ins); seeds the provider-flagged tenant + probe tenant; loads a gated descriptor into the live catalog in-process |
| In-app provider surface | `web/src/App.tsx` (`ProviderOnboard`) + `web/src/api.ts` (`onboardProvider`) | the supply-side form: submit a vendor's API surface → listed live, or the gate-rejection reason |
| **The 0.3 gate demo** | `web/e2e/provider-onboard.spec.ts` | provider self-onboards a vendor in-browser → consumer chats through the freshly self-listed vendor → forge ledger, end-to-end |

## Run it

```bash
cd web
npm install                 # once (pulls @playwright/test)
npm run test:e2e:install    # once — installs the Chromium browser binary
npm run test:e2e            # vite build && playwright test (headless, green)
```

The seed key is `fr-sk-0123456789abcdef0123456789abcdef` (the `dev-1` leaf), identical across the
Go and browser harnesses.

## Where freerouter-569 (the 0.1 gate) extends this

Full detail lives at the bottom of `web/e2e/signin-stream.spec.ts`. In short, 569 reuses this exact
harness (same seeded meter, same real browser) and adds:

- **Chat step** — after sign-in, navigate to the Chat surface (Web lane, `freerouter-1e4`), submit a
  prompt, assert a metered `chat.completion` streams back token-by-token over the **same**
  authenticated-SSE plumbing this slice exercises (`internal/core/stream.go`), egressing through
  forge via the routing lane (`freerouter-ffa`). To seed a priced model + mock upstream for that
  egress, boot `cmd/e2egateway` from the `internal/metertest` fixture wiring (`SetPrice` +
  `SetOperatorCredential` + `Upstream`) instead of the bare tenant tree.
- **Onboarding step** — before the chat step, drive the onboarding/keys flow (`freerouter-1e4`)
  down to the same sign-in this slice performs; the sign-in assertions here are 569's checkpoint
  that onboarding lands the user in a resolved tenant context.
