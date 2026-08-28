# Dev forge instance — ground-source metering target for freerouter tests

> **⚠️ SUPERSEDED (2026-08-21 subsumption).** This runbook describes the OLD model where freerouter
> called a live external **forge** instance for metering. That dependency is **severed**: metering
> is now freerouter's own in-repo **`metering/`** library (see `CLAUDE.md`,
> `docs/design/metering-library.md`). Nothing reads `FORGE_BASE_URL` anymore, and the boundary is
> now INTERNAL (product code ↔ the `metering/` library behind the `frmeter` seam), not a network
> call to forge. Ground-source metering is now proven against the in-repo library's own durability
> suite (`internal/metertest/durability*_test.go`, SQLite + Postgres + Azure Table). This doc and
> its `scripts/forge-dev/` helpers are kept only for historical reference; do NOT use them to wire a
> live forge dependency back in.
>
> **What this ORIGINALLY gave you:** a repeatable, self-standable way to bring up a real **forge**
> process locally with **zero cloud dependencies**, provision a tenant + credential, make a
> **metered** inference call, and read that tenant's usage back from forge's ledger API — so
> freerouter's tests could assert against a **real** meter. (Now handled in-repo — see the banner.)

## TL;DR

```bash
# from the freerouter repo root
./scripts/forge-dev/forge-smoke.sh
```

Prints `GREEN: ... token values match (in=11 out=7)` and exits `0` when a metered call was
recorded and read back correctly. Builds forge from the sibling checkout on first run (~5s), needs
no Azure account, no secrets, no docker.

## Prerequisites

| Need | Why | Notes |
|---|---|---|
| `forge` checkout at `/home/baron/projects/forge` | source of the binary | override with `FORGE_REPO=...`; or pass a prebuilt `FORGE_BIN=...` |
| Go toolchain | builds `forge` | forge is `go 1.24`; any ≥1.24 works (built here on 1.26) |
| `python3` | mock upstream + assertion | stdlib only, no pip installs |
| `curl` | drives forge's HTTP API | |

**No Azure, no Azurite, no docker, no cloud secret is required for the default (in-memory) path.**

## How forge runs locally (the mechanism)

forge is a single Go binary that is a plain `net/http` server (`forge serve`). Everything cloud is
opt-in by env var; absent those vars it runs **fully in-memory**.

1. **No `AZURE_STORAGE_ACCOUNT` → in-memory stores.** `forge serve` wires in-memory key/auth,
   ratelimit, meter, billing, alias stores when `AZURE_STORAGE_ACCOUNT` is unset
   (`forge/cmd/forge/main.go`, the `azAccount == ""` branches). State lives only in the running
   process — perfect for an ephemeral per-test-run meter.
2. **`--bootstrap-key` mints a root account + key** on start and prints `FORGE_ROOT_KEY=forge-ak-…`
   to stdout (`bootstrapRootKey`, `main.go`). That key is `root` role and administers everything.
3. **No cloud provider needed for a metered call.** forge's real providers are AWS Bedrock / Mantle
   (need AWS creds). The escape hatch is the **local provider**: set
   `FORGE_LOCAL_BASE_URL=http://host:port` and forge treats that URL as an **OpenAI-compatible**
   backend (`internal/provider/local.go`, "LiteLLM/Ollama/vLLM"). forge:
   - polls `GET {base}/v1/models` and auto-registers each returned model as a **zero-cost
     `path: local`** catalog entry (`runLocalDiscovery` in `main.go`, `SyncDynamic`);
   - relays chat via `POST {base}/v1/chat/completions` and reads back the response's `usage`
     block — **those token counts are what forge meters** (`LocalProvider.Call`, reads
     `usage.prompt_tokens` / `usage.completion_tokens`).
   We supply a tiny deterministic mock (`scripts/forge-dev/mock-openai-provider.py`) as that
   backend, so a metered call needs **no real model and no secret**.
4. **The tenant.** `POST /v1/accounts` (root-authed) creates a sub-account and returns its
   `account_id` + a one-shot `admin_key`. Creating it with `billing_provider:"none"` bypasses the
   balance check, so the call is authorized **without funding** — it is still fully metered
   (funding/balance is a separate forge ledger concern; see "Showing cost" below).
5. **The ledger read.** `GET /v1/usage?account_id=<tenant>` (root/admin-authed) returns the
   recorded usage events for that tenant (`handleGetUsage`, `internal/handler/billing.go`), each
   with `account_id`, `model_id`, `input_tokens`, `output_tokens`, `cost_usd`, `status`,
   `timestamp`. This is what freerouter tests assert against.

### The forge endpoints freerouter depends on here

| Method / path | Auth | Purpose |
|---|---|---|
| `GET /health` | none | readiness |
| `GET /v1/models` | any key | catalog (confirms local model discovered) |
| `POST /v1/accounts` | root/admin | provision a tenant → `{account_id, admin_key}` |
| `POST /v1/chat/completions` | tenant key | OpenAI-compatible **metered** call |
| `GET /v1/usage?account_id=…` | root/admin | read the tenant's ledger events |
| `GET /v1/me/balance`, `GET /v1/whoami` | any key | tenant self-introspection |

(Ledger/credit admin lives at `POST /v1/billing/accounts/{id}/credit` etc. — forge's domain.)

## The smoke check — what it proves

`scripts/forge-dev/forge-smoke.sh` runs the full ground-source loop with a **hard wall-clock
timeout** (default 90s; no monitor-waiting):

1. build/locate forge → 2. start the mock OpenAI upstream → 3. `forge serve --port 8477
--bootstrap-key` in-memory, `FORGE_LOCAL_BASE_URL` = the mock → 4. wait for local model discovery →
5. `POST /v1/accounts` to provision a tenant → 6. one `POST /v1/chat/completions` **as the tenant**
→ 7. poll `GET /v1/usage?account_id=<tenant>` and **assert** the metered `input_tokens`/
`output_tokens` equal exactly what the mock reported (`11`/`7`) and are attributed to
`mock-echo-1`. Everything is torn down on exit; nothing is left running and no repo is modified.

Sample GREEN tail:

```
[smoke] raw ledger: {"data":[{"account_id":"acct-…","model_id":"mock-echo-1",
        "sovereignty":"open","input_tokens":11,"output_tokens":7,"status":"ok",…}],…}
[smoke] ledger: events=2 model(s)=['', 'mock-echo-1'] input_tokens=11 output_tokens=7
[smoke] GREEN: metered call recorded and read back from forge ledger; token values match (in=11 out=7)
```

(The extra `model_id:""` zero-token event is forge's account-creation audit record — harmless; the
assertion sums tokens so only the real inference event contributes.)

### Knobs

| Env | Default | Meaning |
|---|---|---|
| `FORGE_REPO` | `/home/baron/projects/forge` | forge source checkout |
| `FORGE_BIN` | *(build from repo)* | use a prebuilt forge binary instead of building |
| `FORGE_PORT` | `8477` | forge listen port |
| `MOCK_PORT` | `8577` | mock upstream port |
| `HARD_TIMEOUT` | `90` | whole-run wall-clock cap (seconds) |

## Pointing freerouter's own tests at forge

Two supported shapes; both are "real forge, real meter":

- **Ephemeral (recommended for CI):** a test's setup does exactly what the script does — start
  `forge serve` in-memory with `FORGE_LOCAL_BASE_URL` pointed at a fake upstream, capture
  `FORGE_ROOT_KEY` from stdout, provision a tenant via `POST /v1/accounts`, and afterward read
  `GET /v1/usage`. The script is the executable spec; a Go/other harness mirrors these HTTP calls.
  freerouter's own gateway can be inserted between the client and forge once it exists — forge is
  just the metering egress it routes through.
- **Point-at a long-lived instance:** run `forge serve` once (optionally Azurite-backed, below) and
  set `FORGE_BASE_URL` + a provisioned key in the test env. Use when you want state to persist
  across runs.

## Showing non-zero cost (optional)

Local models are registered at **zero price**, so `cost_usd` is `0` and balances don't draw down —
token metering is still fully exercised (what the smoke check asserts). To also exercise the
**billing** ledger with a dollar cost, set a price for the model after start:

```bash
curl -sS -X POST "$FORGE_BASE/v1/pricing" -H "Authorization: Bearer $ROOT_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model_id":"mock-echo-1","input_per_mtok":1.0,"output_per_mtok":2.0}'
```

then `GET /v1/usage` reports a non-zero `cost_usd`, and a tenant created **with** a balance
(`billing_provider` other than `none`, funded via `POST /v1/billing/accounts/{id}/credit`) will
draw down. This is optional for the metering-infra outcome; the base smoke check proves token
metering, which is the ground-source requirement.

## Optional: durable state via Azurite (Azure Table Storage emulator)

The in-memory path loses state on restart. For a dev instance whose ledger **survives restarts**
(closer to prod, which uses Azure Table Storage), forge speaks to **Azurite** — no real Azure
account or secret needed; forge special-cases the emulator's well-known account/key internally
(`isAzurite`, `azuriteTableBaseURL`, `azuriteSharedKey` in `main.go`).

```bash
# Azurite (docker): exposes blob:10000, queue:10001, table:10002
docker run -d --name azurite -p 10000:10000 -p 10001:10001 -p 10002:10002 \
  mcr.microsoft.com/azure-storage/azurite

# forge against Azurite — the well-known emulator account name is the switch:
env AZURE_STORAGE_ACCOUNT=devstoreaccount1 \
    FORGE_LOCAL_BASE_URL=http://127.0.0.1:8577 \
    forge serve --port 8477 --bootstrap-key
```

Relevant env (all defaulted for the standard Azurite ports):
`AZURITE_TABLE_HOST` (`127.0.0.1`), `AZURITE_TABLE_PORT` (`10002`), `AZURITE_BLOB_HOST`,
`AZURITE_BLOB_PORT` (`10000`). forge auto-creates the `ForgeAPIKeys`, `ForgeAccounts`,
`ForgeUsageEvents`, `ForgeBalances`, … tables on first use. Tables persist for as long as the
Azurite container lives, so a bootstrapped root key + provisioned tenants survive `forge` restarts.

> The smoke script deliberately uses the **in-memory** path (fewer moving parts, no docker) because
> per-test metering only needs a live meter within one forge process. Reach for Azurite when you
> want a persistent shared dev instance.

## Files

| Path | Role |
|---|---|
| `scripts/forge-dev/forge-smoke.sh` | the ground-source smoke check (build → provision → meter → read → assert) |
| `scripts/forge-dev/mock-openai-provider.py` | deterministic OpenAI-compatible upstream = forge's local provider |
| `scripts/forge-dev/assert_usage.py` | asserts the ledger's token counts match what was metered |

## Provenance / how this was verified

Verified by executing `forge-smoke.sh` against forge built from `/home/baron/projects/forge` (read
only — forge was **not** modified). The metered call routed through forge's local provider and the
tenant's `/v1/usage` ledger returned `input_tokens=11, output_tokens=7` matching the upstream's
reported usage exactly. Key forge references (read-only): `cmd/forge/main.go` (serve wiring,
`--bootstrap-key`, in-memory vs Azure/Azurite branches), `internal/provider/local.go` (local
provider + usage extraction), `internal/handler/handler.go` (route table),
`internal/handler/billing.go` (`GET /v1/usage`), `internal/handler/admin_accounts.go` (account +
credit endpoints).
