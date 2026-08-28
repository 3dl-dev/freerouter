# Self-hosting freerouter

freerouter runs as a single Go binary. With **zero configuration** it comes up as a real,
durable personal metered gateway: a local SQLite meter file, an OpenAI-compatible surface, and
clean-degrade for every provider and payment feature you have not configured yet.

This guide takes you from that one command to a fully operated marketplace, one config knob at a
time. Everything degrades cleanly when unset — you never have to configure a thing you are not
using.

## Deployment profiles (the shape you are aiming at)

freerouter is one codebase; the deployment identity is **configuration**, not a fork. Three named
profiles (see `docs/design/hoistable-and-operated.md`) mark the path this guide walks:

| Profile | Storage | Providers | Payment | Signup |
|---|---|---|---|---|
| **personal-gateway** | SQLite | BYO / operator keys | off | closed |
| **operated-marketplace** | durable (Postgres / Table) | operator-held keys | on | open |
| **reseller-root** | durable, *their* creds | *their* keys | *their* processor | open |

The zero-config default below **is** the `personal-gateway` profile. The rest of this guide is the
config you add to climb toward `operated-marketplace`.

### Selecting a profile

One env var names the whole shape and seeds sensible defaults for the bundle:

```sh
FREEROUTER_PROFILE=personal-gateway      # the default when unset — private metered gateway, signup closed
FREEROUTER_PROFILE=operated-marketplace  # public marketplace — signup open, payment/spread expected
FREEROUTER_PROFILE=reseller-root         # a third party's own operated root (synonym of operated-marketplace)
```

An unknown value is a clean boot error, not a silent default. `reseller-root` is currently an
**alias** of `operated-marketplace` — the config surface is identical; a reseller simply brings
their own credentials, branding, and spread (all ordinary env, below).

**Precedence: an individual env var always overrides the profile default, which overrides the
hardcoded default.** The profile only sets *defaults* — set `FREEROUTER_SIGNUP`,
`FREEROUTER_METER_BACKEND`, or any other knob explicitly and your value wins. So
`FREEROUTER_PROFILE=personal-gateway FREEROUTER_SIGNUP=open` is a personal gateway that still
self-serves signup. What each profile seeds today:

| Profile | Signup default | Backend default | Who it's for |
|---|---|---|---|
| `personal-gateway` (default) | **closed** | `sqlite` | one operator's own private metered gateway |
| `operated-marketplace` | **open** | `sqlite`¹ | a public marketplace you operate |
| `reseller-root` | **open** | `sqlite`¹ | a third party standing up their own root (alias of operated) |

¹ The backend default is SQLite for every profile; an operated deployment is expected to set a
durable **networked** backend explicitly — `FREEROUTER_METER_BACKEND=postgres` (or `tablestorage`)
with a DSN (see §2).

**Signup knob** — `FREEROUTER_SIGNUP=open|closed` gates the unauthenticated self-serve signup
routes (`POST /api/v1/signup` and `POST /api/v1/providers/signup`). When closed those routes are
simply not mounted (a request returns `404`); every other route — top-up, checkout, webhook,
payout, and the metered path — is unaffected. Unset → the profile default above.

---

## 1. One-command quickstart

Pick whichever you have on hand — all three yield the same gateway on `http://localhost:8080`.

**Docker Compose** (builds the image, keeps the meter on a named volume):

```sh
docker compose up
```

**Make** (build + run the binary locally):

```sh
make run
```

**Go directly** (no clone-time tooling beyond the Go toolchain):

```sh
go run ./cmd/freerouter
```

Verify it is up:

```sh
curl -s -o /dev/null -w '%{http_code}\n' http://localhost:8080/healthz   # -> 200
```

The health endpoint is `GET /healthz` (and the alias `GET /health`). There is **no**
`/api/v1/health`.

On first boot with no configuration you will see log lines like:

```
gateway: POLAR_WEBHOOK_SECRET unset — Polar webhook receiver disabled (payment-IN webhook route absent)
gateway: POLAR_ACCESS_TOKEN unset — Polar checkout disabled (POST /api/v1/credits/checkout returns 503)
local: freerouter listening on :8080
```

Those are the clean-degrade messages, not errors: the gateway is running; payment and any absent
providers are simply not wired yet. A `freerouter-meter.db` SQLite file is created next to the
binary (or on the compose named volume) and holds your metering ledger.

---

## 2. Choose your storage backend

Two env vars pick the durable meter backend. SQLite is the default and needs nothing.

| Env var | Values | Default |
|---|---|---|
| `FREEROUTER_METER_BACKEND` | `sqlite`, `postgres`, `tablestorage` | `sqlite` |
| `FREEROUTER_METER_DSN` | backend connection string | `freerouter-meter.db` (SQLite file path) |

- **SQLite (default):** a local file. Great for a personal gateway. In Docker it lives on the
  `freerouter-data` named volume so it survives restarts.
- **Postgres:** set `FREEROUTER_METER_BACKEND=postgres` and `FREEROUTER_METER_DSN` to a
  `postgres://…` connection string. The `docker-compose.yml` ships a commented-out `postgres`
  service — uncomment it and the two `FREEROUTER_METER_*` lines to switch.
- **Azure Table Storage:** set `FREEROUTER_METER_BACKEND=tablestorage` with the corresponding DSN.
  This is the scale-to-zero backend for serverless hosting.

Switching backends is a config change only — freerouter names the backend; the in-repo metering
library owns every store.

---

## 3. Add inference providers

Out of the box the catalog is empty, so model requests to an unconfigured vendor return `404`.
Providers are onboarding bundles (JSON descriptors, exactly what the `onboard-vendor` skill emits)
loaded read-only at cold start from a directory:

| Env var | Meaning |
|---|---|
| `FREEROUTER_CATALOG_DIR` | directory of `*.json` onboarding bundles, loaded at boot |

Each bundle names the env var its operator credential is read from. The two providers built in
today:

| Provider | Credential env |
|---|---|
| DeepInfra | `DEEPINFRA_API_KEY` |
| AWS Bedrock | `AWS_REGION` + `BEDROCK_ROLE_ARN` |

The secret lives only in the environment — never in a committed file, never in the meter store. If
a provider's key is absent, that vendor's models are unregistered and requests to them `404`. A
malformed bundle is a hard boot error (so you learn at start-up, not at first request).

---

## 4. Set operator economics

When you route on operator-held keys and take a spread, two knobs describe the split:

| Env var | Meaning | Default |
|---|---|---|
| `FREEROUTER_OPERATOR_ROOT` | operator root account id | `op-root` |
| `FREEROUTER_OPERATOR_SPREAD` | operator's cut, a fraction in (0,1) | `0.20` |
| `FREEROUTER_PROVIDER_ACCRUAL` | credit provider tenants their share on each settle | on |

freerouter computes no price of its own; the spread only splits the meter's settled cost. The
provider earns `settled_cost × (1 − spread)`. Set `FREEROUTER_PROVIDER_ACCRUAL` to
`off`/`false`/`0`/`no` to disable the supply-side earning leg (the operator then keeps the full
cost).

---

## 5. Optionally enable payment

Payment is off until you configure a processor. The shipped integration is Polar. **Absent → the
payment endpoints return a clean `503` and the webhook route is simply not mounted** — the gateway
otherwise runs normally.

| Env var | Effect when set |
|---|---|
| `POLAR_ACCESS_TOKEN` | enables hosted checkout (`POST /api/v1/credits/checkout`) and provider payouts (`POST /api/v1/payouts`); unset → both return `503` |
| `POLAR_WEBHOOK_SECRET` | mounts the payment-IN webhook receiver (`POST /api/v1/credits/webhook/polar`); unset → route absent |
| `POLAR_API_BASE` | overrides the Polar API base (sandbox host, proxy, or a test mock) |
| `CHECKOUT_SUCCESS_URL` | post-payment redirect URL passed onto the checkout |

> **Go-live is operator-reserved.** Wiring real payment credentials and taking real charges/payouts
> is an externally visible, spend-committing step. The config above lets you build and test the
> payment seam behind your own secret; flipping it to a live account is a deliberate operator
> decision, not part of standing up the gateway.

---

## Reference: every config knob

All of these degrade cleanly when unset.

| Env var | Default | Purpose |
|---|---|---|
| `FREEROUTER_PROFILE` | `personal-gateway` | deployment preset: `personal-gateway` / `operated-marketplace` / `reseller-root` (seeds defaults; unknown → boot error) |
| `FREEROUTER_SIGNUP` | (from profile) | self-serve signup: `open` / `closed` (overrides the profile) |
| `FREEROUTER_METER_BACKEND` | `sqlite` | durable backend: `sqlite` / `postgres` / `tablestorage` |
| `FREEROUTER_METER_DSN` | `freerouter-meter.db` | backend connection string |
| `FREEROUTER_LISTEN_ADDR` | `:8080` | TCP listen address (falls back to `PORT_ADDR`) |
| `FREEROUTER_CATALOG_DIR` | (empty catalog) | directory of provider onboarding bundles |
| `FREEROUTER_OPERATOR_ROOT` | `op-root` | operator root account id |
| `FREEROUTER_OPERATOR_SPREAD` | `0.20` | operator cut, fraction in (0,1) |
| `FREEROUTER_PROVIDER_ACCRUAL` | on | credit provider tenants their share on settle |
| `DEEPINFRA_API_KEY` | — | DeepInfra operator credential |
| `AWS_REGION` + `BEDROCK_ROLE_ARN` | — | AWS Bedrock operator credentials |
| `POLAR_ACCESS_TOKEN` | — | Polar checkout + payouts (unset → 503) |
| `POLAR_WEBHOOK_SECRET` | — | Polar payment-IN webhook (unset → route absent) |
| `POLAR_API_BASE` | Polar host | override Polar API base |
| `CHECKOUT_SUCCESS_URL` | — | post-payment redirect URL |

## Health and operations

- **Health:** `GET /healthz` (alias `GET /health`) → `200`.
- **Data:** the SQLite meter file is your ledger of record; back it up (or use Postgres/Table for a
  networked store). In Docker it is on the `freerouter-data` named volume.
- **Stop:** `Ctrl-C` for the binary, `make down` / `docker compose down` for compose.
