# freerouter — monorepo layout & the portable-core / host-adapter seam

> Foundation reference (`freerouter-ebc`). This documents **where things live** and the **one seam
> that the whole build rests on**: a portable, host-agnostic gateway core with thin per-host
> adapters. Read it before adding a route, a host, or a web surface. Boundaries here are invariants,
> not suggestions — the conductor rejects work that violates them (`orchestration-conductor.md`
> §Invariants).

## Stack

- **Gateway:** one Go `net/http` handler (Go 1.24). Module `github.com/3dl-dev/freerouter`.
- **Web:** a static TypeScript + React (Vite) SPA, served from storage/CDN — decoupled from the
  gateway (no co-located server session).
- **Single monorepo** (operator-approved). One version source. One smoke test spans both halves.

## Directory map

```
freerouter/
├── go.mod                       module github.com/3dl-dev/freerouter
├── cmd/
│   └── freerouter/main.go       tiny entrypoint: pick a host adapter, serve the core. Nothing else.
├── internal/
│   ├── version/
│   │   ├── VERSION              ← SINGLE SOURCE OF VERSION (the only place the version string lives)
│   │   └── version.go           embeds VERSION; exposes version.Version() + version.Name
│   ├── core/                    ← the PORTABLE, HOST-AGNOSTIC gateway (imports no host/SDK)
│   │   ├── handler.go           NewHandler(Config) http.Handler; ServeMux; /health
│   │   ├── openai.go            OpenAI/OpenRouter wire types (mirrors the oracle shape)
│   │   ├── completions.go       skeleton POST /chat/completions (stub; non-stream + SSE)
│   │   └── sse.go               flush-per-event SSE writer (shape inherited from forge)
│   └── host/                    ← the SEAM: adapters that bind the core to a runtime
│       ├── host.go              Adapter interface + shared net/http serve helper
│       ├── local.go             LocalAdapter (local / container / k8s / VM — the default)
│       └── azure.go             AzureFuncAdapter (FC1 custom handler) + Select()
├── deploy/
│   └── azure/                   Azure Functions FC1 artifacts (inherited from forge; build-verified)
│       ├── host.json            customHandler + enableProxyingHttpRequest:true
│       ├── function.json        catch-all httpTrigger route "{*route}", anonymous
│       ├── proxy/function.json  second identical catch-all trigger (mirrors forge)
│       ├── main.bicep           FC1/FlexConsumption plan, custom runtime, scale-to-zero
│       ├── parameters/*.example example bicepparam (real ones are gitignored)
│       └── deploy.sh            build+package+validate; live deploy is operator-reserved
├── web/                         static TS/React SPA shell
│   ├── src/App.tsx              authenticated-shell placeholder + marketplace nav skeleton
│   ├── src/main.tsx             React entry
│   ├── index.html  vite.config.ts  tsconfig.json  package.json
│   └── dist/                    build output (gitignored) — ships to storage/CDN
├── scripts/
│   └── smoke.sh                 CI-style smoke: boots gateway + web shell, probes both
└── docs/dev/layout.md           this file
```

## The host-adapter interface (the seam)

The gateway core is a single `http.Handler`. It knows nothing about Azure, Lambda, or containers.
Every host attaches through one small interface (`internal/host/host.go`):

```go
type Adapter interface {
    Name() string                                   // stable id for logs/diagnostics
    Serve(ctx context.Context, h http.Handler) error // bind h to this host; block until ctx done
}
```

**Dependency direction is one-way: `host → core`.** The core never imports `host` (or any host SDK).
If a host detail seems like it needs to live in the core, it belongs in an adapter instead.

`host.Select(localAddr)` chooses the adapter from the environment: the Azure FC1 adapter when the
Functions host injects `FUNCTIONS_CUSTOMHANDLER_PORT`, otherwise the local/container adapter.
`cmd/freerouter/main.go` is just `adapter.Serve(ctx, core.NewHandler(cfg))`.

### What lives where (do not blur these)

| Concern | Home | Why |
|---|---|---|
| Routing, request/response, wire shape | `core` | identical on every host; host-agnostic |
| SSE flush-per-event, `[DONE]`, `X-Accel-Buffering:no` | `core` (`sse.go`) | only needs `http.Flusher`; not host-specific |
| TCP bind / port env var / runtime loop | `host` adapter | the one thing that differs per host |
| `http.Server` tuning (`WriteTimeout=0`, graceful drain) | `host` (`serveHTTP`) | a server/host concern, not app logic |
| FC1 plan, `host.json`, `function.json`, bicep | `deploy/azure` | deploy artifacts, outside the binary |

### Adding a new host (e.g. AWS Lambda `RESPONSE_STREAM`, `freerouter-2cb`)

Add **one file** in `internal/host/` implementing `Adapter`, and extend `Select`. **You must not
touch `internal/core/`.** If you find you need to, the seam is wrong — fix the seam, not the core.
The Lambda adapter wraps the same `core.NewHandler(...)` `http.Handler`; only the edge (Lambda
runtime / Function URL streaming) is new.

## Invariants this layout enforces

- **Portable core, host-agnostic.** `core` imports no host SDK. Adapters are thin and additive.
- **Stateless, scale-to-zero.** No in-process/session state anywhere — auth is token-based; any
  durable state is forge's or an external store. Adapters add none.
- **forge owns tenancy + metering.** `core` has NO usage table, NO balance column, NO tenant model.
  `usage.cost` / `usage.is_byok` are forge-metered at egress and are deliberately absent from the
  skeleton response (guarded by a test). See `openrouter-oracle.md` §3 (MOAT-DIVERGE).
- **Serverless streaming inherited, not re-derived.** The FC1 + custom-handler +
  `enableProxyingHttpRequest` + flush-per-event pattern comes verbatim from forge
  (`docs/design/serverless-hosting.md`). Do not re-research it.

## Versioning

`internal/version/VERSION` is the **only** place the version string lives. `version.go` embeds it;
release machinery reads the same file (`cat internal/version/VERSION`). No script, Makefile, CI job,
or other Go literal may hard-code the version. To bump: edit that one file.

## Build / test / run

```sh
go build ./...              # build the gateway
go test ./...               # Go unit/integration tests (ground-source: real handler via httptest)
npm install --prefix web    # web deps
npm run build --prefix web  # build the static SPA -> web/dist
bash scripts/smoke.sh       # cross-component smoke: boots gateway + web shell, probes both
bash deploy/azure/deploy.sh # build-verify the Azure FC1 package + validate bicep (no live deploy)
./freerouter --version      # prints "freerouter <version>" from the single source
```

A live Azure deploy (`FREEROUTER_ALLOW_DEPLOY=1`) is **operator-reserved** — externally visible /
spend-committing. The foundation build-verifies the artifacts only.
