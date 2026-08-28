# Live-provider verification runbook

> Everything in CI runs against **mock upstreams** (`cmd/e2egateway`) or **captured schemas**
> (`test/oracle/openrouter/*`). This runbook proves the REAL vendor wires work end-to-end with
> real keys. It is the honest closure of the "is it actually functional against live providers?"
> gap (freerouter-169). Nothing here needs an OpenRouter key — OpenRouter is only the oracle,
> never a runtime dependency.

## One command
```
make live-verify
```
Runs every `//go:build livevendor` adapter + parity test with `-count=1`. Each self-SKIPS when
its key is unset, so run it with any subset of keys: PASS for what's wired, SKIP for the rest,
non-zero exit only on a genuine FAIL. Prints a per-provider PASS/SKIP/FAIL table.

## Keys — set any subset, then run
| Provider | Env vars |
|---|---|
| **Amazon Bedrock** (Claude family + Nova, real Converse wire) | `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_REGION` (opt: `BEDROCK_ROLE_ARN`, `BEDROCK_LIVE_MODEL`) |
| **DeepInfra** | `DEEPINFRA_API_KEY` |
| **Groq** | `GROQ_API_KEY` |
| **Together** | `TOGETHER_API_KEY` |
| **Fireworks** | `FIREWORKS_API_KEY` |
| **Mistral** | `MISTRAL_API_KEY` |
| **Hyperbolic** | `HYPERBOLIC_API_KEY` |
| **Novita** | `NOVITA_API_KEY` |

Put them in the shell env (or a sourced file) before `make live-verify`. Keys are read as a
reference only — never logged, never committed (the `oss-clean` gate enforces that).

## What a PASS proves
The live adapter test dials the REAL vendor, sends a real chat (and, where covered, a real
stream), and asserts a well-formed response. The parity `livevendor` cross-check additionally
compares the served-provider metadata against the vendor's real behavior. A PASS here upgrades
that provider from "conforms to the documented contract" to "observed working against the live
vendor."

## Registry probe — the 42 doc-grounded vendors (`vendors.registry.json`)
The registry base_urls + auth are **doc-grounded, not yet live-probed**. A wrong base_url can't
ship a broken vendor (the onboard **Probe** rejects it), but it also hasn't been confirmed live.
To probe the ones you hold keys for:

1. Boot a real instance with a durable store:
   `go run ./cmd/freerouter -addr 127.0.0.1:8080` (set the store DSN per `cmd/freerouter` flags).
2. Export `<SLUG>_API_KEY` for each vendor to probe (slug upper-cased, non-alnum→`_`; e.g.
   `SILICONFLOW_API_KEY`, `NVIDIA_API_KEY`, `CEREBRAS_API_KEY`).
3. Assemble + submit descriptors:
   `go run ./cmd/vendorgen -post http://127.0.0.1:8080 -secret $ONBOARD_SECRET`
   Each vendor prints `OK` or `stage/reason`; a base_url that doesn't actually serve
   `/chat/completions` fails the live Probe here — that's the real grounding check.

Record which slugs probe-clean vs fail; the failures are the registry rows that need a corrected
base_url/auth (a data fix, no code).

## Honesty note
Until this runbook is actually run with real keys and its results recorded, the correct status
for live-provider connectivity is **UNVERIFIED** — do not report the registry vendors or the
compiled adapters as "working" on the basis of mock-upstream/doc-grounded evidence alone.
