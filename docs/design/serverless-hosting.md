# Serverless hosting — how forge runs on Azure Functions with streaming, and how freerouter mirrors it

> Grounding reference. Every claim cites `forge` (sibling repo at `/home/baron/projects/forge`),
> read-only. Where forge's code and its older design doc disagree, **the code is authoritative** —
> `docs/design/mvp-proxy.md` describes a non-streaming MVP that has since been superseded by a
> working streaming implementation on a different Azure plan. Gaps are flagged explicitly.

freerouter's mandate: run efficiently on **serverless/stateless infra — Azure Functions first,
portable to Lambda / containers / local — with scale-to-zero and HTTP response streaming, "just
like forge."** This doc distills exactly how forge achieves that so freerouter inherits the pattern
instead of reinventing it.

---

## 1. Hosting target & runtime

**Confirmed: Azure Functions, custom-handler worker model, Go binary, Flex Consumption (FC1) plan.**

- The function app is an **Azure Functions custom handler** running a single Go binary. `host.json`
  declares `customHandler.description.defaultExecutablePath: "forge"` with `arguments: ["serve"]`,
  and critically **`enableProxyingHttpRequest: true`** (`forge/host.json:3-14`). The extension
  bundle is `[4.*, 5.0.0)`.
- The HTTP trigger is a catch-all: `function.json` binds an anonymous `httpTrigger` on
  `route: "{*route}"` for GET/POST/PUT/DELETE/PATCH, with an `http` out binding
  (`forge/function.json`). A second identical trigger exists under `proxy/function.json`.
- The binary is a **standard Go `net/http` server**. `forge serve` builds an `http.Server` whose
  `Handler` is `handler.NewWithDeps(deps)`, which **returns a plain `http.Handler`**
  (`forge/internal/handler/handler.go:116`). It listens on the port Azure injects via
  `FUNCTIONS_CUSTOMHANDLER_PORT` (`forge/cmd/forge/main.go:485-491`).
- **Plan: Flex Consumption (FC1), Linux** — `sku: { name: 'FC1', tier: 'FlexConsumption' }`,
  `kind: 'functionapp,linux'` (`forge/infra/main.bicep:169-181`). Runtime is
  `functionAppConfig.runtime: { name: 'custom', version: '1.0' }`
  (`forge/infra/main.bicep:224-225`).
- Deploy path: Bicep (`infra/main.bicep`) + `infra/deploy.sh`, bootstrap scripts under
  `infra/scripts/`, deployed from a **blob container** using a user-assigned managed identity
  (`forge/infra/main.bicep:211-223`) — Flex Consumption deploys from blob, **not**
  `WEBSITE_RUN_FROM_PACKAGE` (explicitly forbidden on FC1, `main.bicep:240-244`).
- Binary size ~20 MB (`forge/forge`, 20,775,242 bytes). Cold start budgeted at 200-400 ms for a
  15-25 MB Go binary (`forge/docs/design/mvp-proxy.md:74`).

---

## 2. Streaming mechanism — THE key finding

### The Azure constraint forge actually hit, and how it was solved

Azure's **classic Consumption plan (Y1) buffers the entire custom-handler response**, so SSE
streaming returned **501 / never streamed**. forge's fix was a **plan migration, not a code trick**:

> "Y1 (Consumption plan) has been decommissioned — FC1 validated streaming (custom handler
> **response streaming was 501 on classic Y1 Consumption because it buffered the whole response**)
> and is now the sole function app." — `forge/infra/main.bicep:162-167`

So the streaming stack is **three cooperating layers**:

1. **Plan = Flex Consumption (FC1).** This is the layer that permits unbuffered/incremental
   responses through the Functions host at all. Classic Y1 cannot do it. (`main.bicep:162-181`)
2. **`enableProxyingHttpRequest: true` in `host.json`** (`forge/host.json:11`). This tells the
   Functions host to **proxy the raw HTTP request/response directly to the custom handler's local
   port** rather than wrapping it in the Functions JSON payload envelope. The Go server owns the
   real `http.ResponseWriter`, so whatever it flushes goes to the client.
3. **A Go handler that flushes after every event.** With the host proxying and the plan not
   buffering, ordinary `net/http` flushing streams end-to-end.

### The concrete code path that writes streamed chunks

**`forge/internal/handler/sse.go`** — `sseWriter` is the flush-after-every-write primitive:

- `newSSEWriter` (`sse.go:87-101`) requires the `ResponseWriter` to implement `http.Flusher`
  (errors "cannot stream" otherwise), sets `Content-Type: text/event-stream`, `Cache-Control:
  no-cache`, `Connection: keep-alive`, **and `X-Accel-Buffering: no` to defeat nginx/Azure proxy
  buffering**, then commits `200` and **flushes the headers immediately** so the client sees the
  status line before any body.
- `writeData` (`sse.go:104-110`) writes `data: <payload>\n\n` **and calls `s.flusher.Flush()`** —
  this is the load-bearing line: bytes reach the client per-event instead of being buffered until
  the handler returns. `writeEvent`, `writeDone` (`data: [DONE]`), and `ping` (`: ping` keep-alive)
  follow the same write-then-`Flush()` shape (`sse.go:113-149`).

**`forge/internal/handler/completions_stream.go`** — the relay loop:

- `serveStreamingCompletion` (`:234`) obtains an upstream provider `CallStream`, then
  `newSSEWriter(w)`, then calls `streamProviderToClient` (`:438`).
- `streamProviderToClient` (`:438-527`) runs a `select` loop over three channels:
  - **upstream event** → translate to OpenAI `chat.completion.chunk` and `sse.writeData(payload)`
    (flushes) (`:512-522`);
  - **keep-alive ticker** (`streamKeepAliveInterval = 15s`, `sse.go:15`) → `sse.ping()` to hold the
    connection open through idle-timeout proxies — the comment notes **"Azure front ends idle out
    around 230s"** (`sse.go:11-15`, `completions_stream.go:483-487`);
  - **`ctx.Done()`** → client disconnect or the absolute cap fired; marks `clientGone` and returns
    so settlement still bills the partial stream (`:479-490`).
- A dedicated goroutine owns `stream.Recv()` (providers need serialized Recv) and feeds the loop
  (`:451-464`).

The **Anthropic `/v1/messages`** streaming path is the sibling `serveStreamingMessages`
(`forge/internal/handler/messages_stream.go:42`), using the same `sseWriter` `writeEvent` shape.

### Azure-specific constraints / limits forge documented in code

- **`WriteTimeout` on the `http.Server` is set to `0` (disabled)** because a server-level write
  timeout "aborts long-lived SSE streams mid-response" (`forge/cmd/forge/main.go:497-501`).
- Because the server no longer bounds writes, **per-request deadlines are enforced in the handler**
  via `context.WithTimeout` (`sse.go:57-63`, `withRequestDeadline`): **120 s for non-streaming**
  (`requestDeadlineNonStreaming`, `sse.go:41`) and a **15-minute absolute cap for streaming**
  (`streamMaxDuration`, `sse.go:31`). Every handler on the `WriteTimeout=0` server MUST route
  through `withRequestDeadline` or a hung provider holds the connection forever (`sse.go:44-63`).
- The 15-min streaming cap has a **billing invariant**: it MUST stay strictly below
  `billing.DefaultReservationTTL`, or the reconciler refunds an in-flight stream's reservation and
  the request bills \$0 (`sse.go:22-31`) — an invariant asserted by a test. *(freerouter carries
  this same coupling in-repo since the 2026-08-21 subsumption: `frmeter.StreamMaxDuration` MUST
  stay strictly below the `metering/` library's `ReservationTTL()` — C-18 in
  `docs/design/metering-library.md`.)*
- **~15 s keep-alive pings** exist specifically to survive the **~230 s Azure front-end idle
  timeout** (`sse.go:11-15`).

### How freerouter mirrors this

freerouter is *also* a byte-shuffling proxy that must relay an upstream provider's SSE stream to the
client. It should copy the pattern verbatim:

1. **Deploy on Flex Consumption (FC1), never classic Y1** — Y1 buffers and will 501 your stream.
2. **`host.json` custom handler with `enableProxyingHttpRequest: true`**, catch-all `httpTrigger`
   `route: "{*route}"`, anonymous auth (freerouter does its own key auth in-handler).
3. Build the gateway as a **standard `net/http` handler**; write an SSE writer that **flushes after
   every event**, sets `X-Accel-Buffering: no`, and commits + flushes headers before the body.
4. **Disable server `WriteTimeout`**; enforce per-request deadlines (short for non-streaming, a
   generous absolute cap for streaming) via `context.WithTimeout` in the handler.
5. **Emit keep-alive pings (~15 s)** while awaiting upstream to survive the ~230 s Azure idle-out.
6. The meter is **in-process** (the in-repo `metering/` library behind the `frmeter` seam), not an
   upstream service: freerouter's stream is a **passthrough of the provider's SSE**, metered inline
   as tokens flow — the same flush-per-chunk relay loop applies, with the real provider as the
   upstream. (This supersedes the withdrawn "tokens exit through forge's sheath" service-call
   framing; see `design.md` §4.)

---

## 3. Statelessness & scale-to-zero

**Nothing durable lives in-process. The function scales to zero.**

- **Scale-to-zero is explicit and deliberate.** FC1 `scaleAndConcurrency` sets
  `instanceMemoryMB: 512`, `maximumInstanceCount: 40`, and **deliberately has NO `alwaysReady`
  block** — the code comment: *"this app must scale to zero when idle (zero-idle-cost is the point
  of this item)"* (`forge/infra/main.bicep:226-238`). ~\$0 idle cost.
- **Per-request state is externalized to Azure Storage:**
  - **Auth / API keys** → Azure Table Storage (`ForgeAPIKeys` table). `serve` wires
    `auth.NewTableStoreFromClient` when `AZURE_STORAGE_ACCOUNT` is set, else an in-memory store for
    dev (`forge/cmd/forge/main.go:90-111`). Auth is **stateless per request** — every request
    re-reads the key record; no server-side sessions.
  - **Rate limiting** → the in-memory `pkg/ratelimit` is called out as "useless for stateless Azure
    Functions"; forge uses **Table Storage ETag-based atomic counters** (`ForgeCounters` table,
    optimistic concurrency with retry) instead (`forge/docs/design/mvp-proxy.md:429-453`).
  - **Balances / accounts / idempotency / products** → external stores injected as `Deps`
    (`main.go:465-481`); metering/ledger is forge's domain.
- **Background goroutines are per-instance and idempotent**, not state: a billing reconciler sweep
  and an optional periodic meter-snapshot flush start under the request context and stop on
  shutdown (`forge/cmd/forge/main.go:509-522`). They rebuild from the external store, so a
  scaled-to-zero instance loses nothing.
- **Cold start:** ~200-400 ms for the ~20 MB Go binary (`mvp-proxy.md:74`); AWS credentials for
  Bedrock are minted at cold start via OIDC federation (Azure managed identity →
  `sts:AssumeRoleWithWebIdentity`), not stored (`mvp-proxy.md:135-142`). **No warmup/keepalive** —
  genuine scale-to-zero is the chosen tradeoff; agent consumers tolerate cold starts and Bedrock
  latency dominates (`mvp-proxy.md:71-74`).
- **Graceful shutdown** on SIGINT/SIGTERM with a 10 s drain (`main.go:504-540`).

---

## 4. Portability

**The serverless coupling is thin and lives almost entirely in `host.json` + `function.json` + the
port env var. The application is a plain `net/http` handler.**

- The entire Azure binding is: read `FUNCTIONS_CUSTOMHANDLER_PORT` and `ListenAndServe`
  (`main.go:485-527`). There is **no Azure SDK in the request path** — the handler is a standard
  `http.Handler` (`handler.go:116`). Swap the trigger shim and the same binary is a normal HTTP
  server.
- **Local:** `forge serve --port 8400` runs with an in-memory key store and no Azure dependency
  (`mvp-proxy.md:570-573`, `main.go:108-110`) — same code, same routes.
- **Containers / any host:** because it is a single self-contained Go binary listening on a TCP
  port, it runs unchanged behind any reverse proxy or in any container. `httpsOnly: true` is set at
  the Azure site level (`main.bicep:210`), not in the app.
- **AWS:** forge's `infra/aws/` Terraform is **only the Bedrock IAM/OIDC provider**
  (`forge/infra/aws/forge-proxy-role.tf:1-10`), **not a Lambda host**. **GAP:** there is **no AWS
  Lambda handler in forge today** (no `aws-lambda-go` / `APIGatewayProxy` anywhere in `cmd/` or
  `internal/`). Lambda portability is *architecturally* available (wrap the same `http.Handler` in
  an adapter such as `aws-lambda-go-api-proxy`), but note **Lambda buffers responses unless you use
  a Lambda Function URL with `RESPONSE_STREAM` invoke mode** — the exact class of buffering problem
  that Y1 had. Not yet proven in forge.

---

## 5. freerouter design implications

What freerouter's **gateway** and **web app** must do to inherit this pattern:

1. **Target Flex Consumption (FC1), not classic Y1.** This is the single most important lesson: the
   plan choice is what makes streaming work at all on Azure Functions. Bake `FC1` + custom runtime
   into freerouter's Bicep from day one; forbid `WEBSITE_RUN_FROM_PACKAGE`/`WEBSITE_CONTENT*`.
2. **Custom handler, `enableProxyingHttpRequest: true`, catch-all `{*route}` trigger, anonymous
   auth.** freerouter authenticates in-handler (its own marketplace keys) — don't lean on Azure
   auth levels.
3. **Ship the gateway as a single self-contained binary that is a plain `net/http` handler.** Keep
   the Azure coupling to `FUNCTIONS_CUSTOMHANDLER_PORT` + `ListenAndServe`. This preserves
   local/container/Lambda portability for free. (Language TBD for freerouter, but the shape — one
   binary, one `http.Handler` — is the portable contract.)
4. **Reuse forge's SSE primitive shape:** flush after every event, set `X-Accel-Buffering: no`,
   commit+flush headers before body, `data: [DONE]` sentinel, and ~15 s keep-alive pings to beat
   the ~230 s Azure idle-out.
5. **Disable server `WriteTimeout`; enforce per-request `context.WithTimeout` deadlines** (short
   non-streaming, generous streaming cap). freerouter's streaming relay is a **passthrough of
   forge's / the provider's SSE** — same select-loop relay, forge is just the upstream.
6. **Stay stateless — and remember freerouter has even less state to externalize than forge.** Per
   the project boundary, freerouter owns UX + routing and **must not** stand up its own
   metering/ledger/tenant store. Route those to forge. Any freerouter-local state (routing config,
   marketplace catalog) belongs in an external store (Table/Blob/DB) or is loaded read-only at cold
   start — never in-process session state. **Do NOT copy forge's billing-reservation TTL invariant
   or reconciler; that is forge's domain** (`sse.go:22-31`).
7. **Scale-to-zero: no `alwaysReady` block** until a human-facing latency requirement actually
   proves cold starts hurt. Keep the ~20 MB-class binary small for 200-400 ms cold starts.
8. **The web app (marketplace UX)** is a separate concern from the streaming gateway. If it is a
   static SPA it can ship from Blob/Static Web Apps; the streaming inference endpoint is the FC1
   custom-handler function. Do not co-locate a stateful web session in the gateway.

### Open gaps / to verify (not determinable from forge code)

- **AWS Lambda streaming is unproven in forge** — no Lambda handler exists; the Function-URL
  `RESPONSE_STREAM` requirement is a known-unknown freerouter would have to validate itself.
- **`enableProxyingHttpRequest` streaming semantics** are inferred from forge's working code +
  Bicep comments; forge has no prose doc that dissects the Functions-host proxying internals beyond
  the "Y1 buffered → FC1 streams" note (`main.bicep:162-167`).
- forge's `docs/design/mvp-proxy.md` still describes a **non-streaming 501 MVP** (`:72`, `:200`);
  that document is stale relative to the shipped streaming code. freerouter should treat the code
  (`sse.go`, `completions_stream.go`, `main.bicep` FC1) as truth, not that doc.
