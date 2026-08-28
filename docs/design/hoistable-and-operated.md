# Hoistable OSS product + our operated instance (one codebase)

> Operator decisions (2026-08-21):
> - **Open code, private operations.** EVERYTHING ships open source. Our commercial edge is a PRIVATE
>   config/deploy OVERLAY (our provider keys + deals + pricing, our branding, our Polar account) — NOT
>   withheld features. So there is NO open-core / licensed-feature machinery to build or police.
> - **Polar-only** billing for our operated instance (our Polar account = the money rail; the in-repo
>   metering ledger = accounting of record). A clean overlay hook is left for any later 3dl-financials
>   integration; nothing else now.

## The principle
**One codebase. Deployment-identity is CONFIGURATION. Our instance is the OSS release + a private
overlay — never a fork.** The degrade-clean-when-unset discipline we already enforce IS the mechanism:
- Nothing configured → a working **personal metered gateway** (SQLite, BYO/no provider keys, test funds,
  no payment).
- Add provider keys → a **gateway** that routes to real models.
- Add a payment processor + open signup → an **operated marketplace**.
- Our instance = that last profile, with our secrets/branding/deals in a layer the public repo never sees.

## Two hard invariants (enforced every merge, same class as the forge-severed / extraction-clean gates)
1. **The OSS core holds ZERO secrets and ZERO "we are the operator."** No committed creds, no baked
   company/branding/domain, no hardcoded operator economics that can't be overridden by config. Enforce
   with a CI/review gate (grep-lint for secrets + operator-specific literals).
2. **Our instance dogfoods the exact release.** The moment we fork, "when I say it's released it works,
   guaranteed" stops being true. Our operated instance = `freerouter <release>` + our private overlay.

## Deployment profiles (the config surface)
A deployment is described by a profile answering: storage backend + DSN, provider set (operator-held keys
vs BYO-only), payment (off / a processor + account), self-signup (open/closed), operator economics
(spread, root id), branding/skin. Named profiles, documented:
- **`personal-gateway`** — SQLite, BYO or operator keys, test funds, no payment, signup closed. The
  zero-config default a self-hoster gets from one command.
- **`operated-marketplace`** — durable backend, operator provider keys, payment ON, open signup, our
  spread. OUR instance is this profile + our private overlay.
- **`reseller-root`** — a third party stands up their OWN operated root (the moat: hoistable = anyone
  instantiates a new wallet root). Same profile, their creds.

## State vs gaps (grounded; refined by the baked-identity audit)
| Concern | Config-driven today | Gap |
|---|---|---|
| Storage | ✅ `metering.Open(Backend, DSN)` | — |
| Providers | ✅ operator-env or BYO; absent → unregistered | keep our provider list + deals in the OVERLAY, not core |
| Payment | ✅ Polar env; absent → 503 | generalize the SEAM to processor-neutral (`pay.Processor`) so a self-hoster can implement Stripe/none; ship only Polar |
| Operator identity / economics | `op-root` + spread seeded at boot | AUDIT: anything baked (branding, product ids, spread, our specifics) → move to the profile config |
| Bring-up | `cmd/freerouter` binary | one-command quickstart (compose + zero-config defaults) = the "anyone spins it up" on-ramp |
| Repo / deploy | single repo | OSS-clean public core vs private overlay (our creds/branding/deals); overlay is OUR commercial config, reserved |
| OSS-clean enforcement | (none) | a merge gate: no secrets, no operator-specific literals in core |

## What's buildable NOW (non-reserved, core mission — "make the marketplace hoistable")
1. **Baked-identity audit → config/profile surface.** Move every operator-specific baked value to the
   profile config; add the named profiles; core becomes operator-agnostic. (Audit report scopes it.)
2. **Payment seam processor-neutralization.** Rename/structure `internal/pay` interfaces to be
   processor-agnostic; Polar stays the shipped impl; a self-hoster can add another. (Polar-only for us — no
   second impl built.)
3. **One-command self-host quickstart.** Zero-config default (SQLite + no payment + BYO keys) via a compose
   file / documented single command; a self-host README (choose storage, add providers, optionally enable
   payment). This is the hoistable on-ramp.
4. **OSS-clean merge gate.** A secret/operator-literal lint over the core, enforced like the extraction gate.
5. **Overlay MECHANISM** (not its contents): how our private config layers over the OSS core (config
   precedence, where our branding/provider-deals/creds plug in) — designed + documented so the overlay is
   pure config, no core changes.

## Reserved to the operator
- **The private overlay CONTENTS** — our real creds, provider deals/pricing, branding, the private deploy
  repo/secrets. (Our commercial config; spend/externally-visible.)
- **Go-live** — real Polar creds, real charges/payouts, prod deployment + distribution channel.
- Any later **3dl-financials integration** beyond Polar (design the hook; wiring it = operator).

## The overlay mechanism, concretely (freerouter-ad9)
This is the MECHANISM (item 5 above), not its contents. It states precisely how an operator's
PRIVATE overlay composes over the OSS core, so our operated instance is `freerouter <release>` +
config — never a fork. Nothing here is committed to the core; the core ships a generic default
for every layer.

### The layers (all config, none committed to core)
| Layer | Surface | Unset default (OSS-clean) | Where read |
|---|---|---|---|
| **Profile** | `FREEROUTER_PROFILE` | `personal-gateway` (SQLite, signup closed, payment off) | `internal/gateway/config.go` |
| **Storage** | `FREEROUTER_METER_BACKEND` + `FREEROUTER_METER_DSN` | SQLite file (durable, service-free) | `config.go` → `metering.Open` |
| **Providers** | `FREEROUTER_CATALOG_DIR` (bundles) + per-vendor key env (`Auth.KeyEnv`) | empty catalog (health/signup/usage still serve) | `config.go` → `LoadCatalogDir` |
| **Secrets** | provider keys, `PAYMENT_ACCESS_TOKEN`, `PAYMENT_WEBHOOK_SECRET`, AWS creds | absent → each seam degrades clean (502/503/route absent) | env only, never a committed file |
| **Payment** | `PAYMENT_PROCESSOR` (+ token/secret) | `polar` selected, but no creds → clean 503 | `gateway.buildPaymentSeam` |
| **Branding** | `FREEROUTER_BRAND_NAME` / `_LOGO_URL` / `_ACCENT` / `_SUPPORT_URL` / `_DOCS_URL` | name "freerouter", no logo, neutral accent, no links | `config.go` → `core.Branding` → `GET /api/v1/branding` |
| **Economics** | `FREEROUTER_OPERATOR_ROOT`, `FREEROUTER_OPERATOR_SPREAD`, `FREEROUTER_PROVIDER_ACCRUAL` | `op-root`, 0.20 spread, accrual on | `config.go` |

### Precedence (strict, top wins)
1. An explicit **individual env var** (e.g. `FREEROUTER_SIGNUP`, `FREEROUTER_BRAND_NAME`) always wins.
2. The **profile** seeds bundle defaults for unset individual knobs (today: signup open/closed).
3. The **hardcoded generic default** (the zero value) is the floor — and it is OSS-clean:
   name "freerouter", empty catalog, no secrets, no operator identity.

The rule: **the core reads config and degrades clean when it is unset.** No layer bakes an operator
value; each is supplied — or not — at deploy. This is the same degrade-clean discipline enforced
everywhere else, applied to identity.

### How the branding layer works (the piece this section adds)
`core.Branding` is optional DISPLAY metadata (name, logo URL/data-URI, accent color, support/docs
links). `LoadConfigFrom` reads `FREEROUTER_BRAND_*` into it (a self-contained, separable block);
`Build` passes it to `core.Config.Branding`; the core serves it read-only and **unauthenticated**
at `GET /api/v1/branding` (it is public display data, like the model catalog — it touches NO
metering, ledger, or tenant model). Unset → the generic default (`version.Name` == "freerouter",
no logo, neutral theme). The SPA fetches it on load and applies the name (document title + header),
the accent (the `--fr-accent` stylesheet variable), the logo, and the links — so an unbranded
gateway renders **identically to before this surface existed**, and an operator skins the product
with zero code change.

### How OUR operated instance is built (illustrative — the values are reserved)
```
OSS release image:   ghcr.io/<oss>/freerouter:<release>      # the exact public artifact, dogfooded
+ private overlay applied at deploy (env / secret store / mounted catalog dir):
    FREEROUTER_PROFILE=operated-marketplace
    FREEROUTER_METER_BACKEND=<durable networked backend>   FREEROUTER_METER_DSN=<from secret store>
    FREEROUTER_CATALOG_DIR=/etc/freerouter/catalog          # our provider bundles (private)
    <PER-VENDOR>_API_KEY=<from secret store>                # our real provider credentials
    PAYMENT_ACCESS_TOKEN=<our Polar token>                  PAYMENT_WEBHOOK_SECRET=<our Polar secret>
    FREEROUTER_BRAND_NAME=<our brand>   FREEROUTER_BRAND_LOGO_URL=<our logo>   FREEROUTER_BRAND_ACCENT=<our color>
```
The image is the OSS release verbatim; only the overlay differs. A third party stands up their OWN
root the same way (`reseller-root` + their own overlay) — that is the moat: hoistable, no center.

### Reserved vs mechanism (restating the boundary for this piece)
- **Mechanism (this, shipped OSS):** the `Branding` struct + `FREEROUTER_BRAND_*` env, the public
  `GET /api/v1/branding` route with its generic default, and the SPA's apply path. Plus the layers/
  precedence above and the `make oss-clean` gate that keeps operator identity out of the core.
- **Reserved (operator overlay CONTENTS):** our real brand name/logo/colors/domain, provider
  credentials and deals, Polar account + product ids, the private deploy repo and its secrets.
  These are supplied at deploy, never committed. The `make oss-clean` gate flags them by SHAPE
  (unknown hostname/email, processor product-id, committed secret) so no overlay content can leak
  into the core — for any hoister, not just us.

## Non-goals (from the decisions)
- No open-core / licensed-feature seams. Everything is open.
- No second payment processor built now (Polar-only); just don't LOCK the core to Polar.
- No monolith, no per-tenant specialization (mallcop-pro etc. are skins/profiles, not forks).
- No theming ENGINE. Branding is a name, a logo, an accent color, and a couple links — optional
  display metadata, not a CSS framework or a layout system.
