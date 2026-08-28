# freerouter — design record

Status: **architecture locked, no code.** This record captures the decisions made with Baron on
2026-08-20 and the questions still open. Update it as rulings change; never silently diverge.

## 1. Problem

OpenRouter (acquired by Stripe, Aug 2026, $7B+) monetizes the *single wallet* — one balance across
every provider — by taking a cut. Self-hosted gateways (LiteLLM, Portkey, Bifrost) remove the cut
but also remove the wallet: you bring your own keys and hold N billing relationships. Neither gives
a self-hoster a way to *be* the wallet for their own customers without renting a payments company's
rails.

## 2. Thesis

A self-hostable inference marketplace built on an **in-repo infinitely-nested-tenant meter** (the
`metering/` library). It provides the wallet UX without the tax, in three modes: run-for-self (BYO
keys), operate-for-others (you hold the wallet, you set the margin), and hand-to-anyone (distributed
as a hoistable recipe). The recursive tenant tree + hoistable distribution means there is no central
wallet to acquire — the structural answer to Stripe owning OpenRouter.

## 3. Separation of concerns (the load-bearing decision)

Since the 2026-08-21 subsumption freerouter owns **both** the inference product **and** the metering
capability it runs on. The boundary that used to sit between two repos is now an **internal** one,
between product code and the isolated `metering/` library.

| Concern | Owner | Notes |
|---|---|---|
| Infinitely-nested tenancy | **`metering/`** (in-repo library) | anything meterable, recursive sub-wallets |
| Metering + ledger | **`metering/`** (in-repo library) | isolated, extraction-clean; the seed of forge 2.0 |
| Inference routing + marketplace UX + product surface | **freerouter** | drives `metering/` behind the internal `frmeter` seam |
| Enterprise tooling (utilization, use-case tools, training-data capture) | **EAF** | consumes freerouter, reimplements neither |
| Distribution / self-grading install | **hoistable** | wraps freerouter |

Product code (routing, adapters, gateway, UX) reimplements none of the meter's responsibilities — it
never stands up a usage table or a balance column; every money fact is a call on the seam.
mallcop-pro's storefront generalizes into freerouter's marketplace and mallcop-pro becomes a
skin/tenant.

## 4. Working ruling — metering is an IN-REPO LIBRARY (subsumed 2026-08-21)

**Metering is freerouter's own in-repo `metering/` library, not an external forge service or an
external forge module.** (This supersedes the earlier "linked forge library" framing of §4, which
itself superseded the "tokens exit through forge's sheath" service-call framing — every earlier
version wrongly located the meter outside freerouter.) The 2026-08-21 subsumption reproduced the old
forge/meterlib surface 1:1 as an isolated top-level package, and **severed the external forge
dependency entirely** (`go list -deps ./... | grep 3dl-dev/forge` is empty; the build is reproducible
off-machine). The infinitely-nested-tenant meter runs **in-process, inside freerouter's own egress
path**: freerouter makes the routing decision and egresses to the provider, but every token passes
through the meter before it can leave the process. Consequences:
- **Un-bypassable billing.** A leaf tenant holds no provider credential and can reach a provider
  *only* through the operator's freerouter binary, whose egress path contains the meter. There is no
  separate service to skip and no network hop to route around.
- **Not overscoped.** The library is the *nested-metering capability only* — no HTTP sheath, no
  separate deployment. It is driven behind the unchanged `internal/meter` (`frmeter`) seam.
- **Ideal for scale-to-zero.** One stateless binary — no always-on service to keep warm.
- **Extraction-clean.** `metering/` imports only stdlib + storage drivers and never the freerouter
  tree, so it can later graduate into **forge 2.0** (a pure infinitely-nested-tenant meter) by a
  subtree-filter + module rename. See `docs/design/metering-library.md`.

Provider credentials: **operator-held root** by default (operator is the wallet, takes the spread);
**BYO-keys per-tenant** opt-in (zero custody). The nested ledger state is externalized to a store the
library owns — product code keeps none.

**forge's through-line (operator, 2026-08-20):** forge's future is a *pure library for
infinitely-nested tenant metering*. The `metering/` library is the seed of that "forge 2.0"; forge
itself remains a separate live repo we neither import nor mutate.

## 5. Sequenced program

1. Stand freerouter fully up: marketplace UX, provider routing, OpenAI-compatible endpoint, real
   prod deployment, billing/payment linked. Serves our own customers first.
2. Cut over EAF and mallcop-pro to consume freerouter (which now carries the meter in-repo).
3. "Minimize forge" is now largely realized by the 2026-08-21 subsumption: freerouter took the
   nested-metering capability in-repo as `metering/`. What remains is forge's own repo direction —
   converging toward "forge 2.0", the pure metering library `metering/` seeds — reserved to the
   operator to reconcile with the forge repo.

Prod deployment and payment integration are externally visible / spend-committing → reserved to
Baron.

**Supply breadth (2026-08-21, freerouter-fd1).** Marketplace breadth comes from **directly-onboarded
providers** wired into `gateway.Build` from env — **AWS Bedrock** (bespoke Converse adapter) and
**DeepInfra** (OpenAI-compatible) — with the **OpenRouter oracle** as the source for future breadth.
The **runtime-Claude descriptor generator is disabled in production** (no live Claude spend):
`gateway.onboardGenerator` returns nil unless a test generator is injected, so the onboard endpoint
degrades to a clean 503. The generation seam is kept **dormant/reversible**, not deleted (see
`docs/design/two-sided-supply.md`).

## 6. Open questions

- Call direction & credential custody per tenant depth (see §4).
- Which surfaces ship in the first marketplace UX (signup, wallet top-up, model catalog, usage
  dashboard) and which defer.
- Payment processor for operated mode (Polar is mallcop-pro's current choice — inherit or
  reconsider).
- Conformance test shape for the product↔`metering/` seam contract (the boundary is now internal).
- What forge's own repo keeps vs. sheds as it converges toward the "forge 2.0" metering library.

## 7. Landscape reference

OSS gateways surveyed elsewhere (forge `docs/research/proxy-landscape.md`): LiteLLM (MIT core),
Portkey (MIT), Bifrost (Apache-2.0), Kong AI Gateway, Helicone. None offer recursive tenancy or a
hoistable self-grading distribution — which is why freerouter is its own inference product over an
in-repo nested-tenant meter, not an adoption of one of them.
