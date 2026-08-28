# Metering Library — subsuming forge/meterlib into freerouter (freerouter-e9c)

> Operator decision (2026-08-21): do NOT vendor forge's internals. SUBSUME the metering
> capability into freerouter as a clean, well-factored in-repo library — built for our use
> case AND extraction-ready as the seed of "forge 2.0 = pure infinitely-nested-tenant metering."
> Severs the machine-local `replace github.com/3dl-dev/forge => …` so builds are reproducible
> off-machine. Grounded design agent read the seam, meterlib, forge internals, and all 3 backends.

## The one hard constraint
freerouter's seam `internal/meter` (package `frmeter`, files `seam.go`+`provision.go`) **does not
change**. Every alias, method signature, sentinel, `ReservationTTL()`, `HTTPStatus()`, and the
compile proof `var _ Meter = (*<lib>.Meter)(nil)` must hold against the new library with a
byte-identical seam. The new `metering` package therefore reproduces `meterlib`'s exported surface 1:1.

## 1. Semantics to preserve (the contract, not the code)
- **Nested-tenant resolution:** tenant = account in a tree via `ParentAccountID`; balance debits at
  the nearest ancestor-or-self with a non-nil BillingProvider (billing terminus; cycle-guarded).
  `BillingProvider=="none"` bypasses balance enforcement (internal/complimentary) — a real branch.
- **Reservation lifecycle (un-bypassable spine):** Reserve = spending pre-decrement THEN balance
  pre-decrement (refund the budget hold if balance depletes) → mint `gen-<16hex>`. Settle = price the
  actual Usage → costMicro; adjust both holds (refund overestimate / charge underestimate — partial
  streams settle on tokens delivered); record UsageEvent; return SettledUsage. Unpriceable model →
  refund BOTH holds then ErrNotFound (nothing leaks). Release = full refund.
  Adjust/Refund are TOCTOU-guarded by atomic `LoadAndDelete` (no double-settle) — every backend must
  honor this atomically. It's the correctness heart of the money path.
- **TTL reconciliation:** `DefaultReservationTTL=30m`; a background Reconciler (+`LoadReservations` at
  Open) refunds holds older than TTL to recover crash-leaked holds.
- **C-18 (DO NOT WEAKEN):** `frmeter.StreamMaxDuration=20m` MUST stay strictly below
  `ReservationTTL()=30m` (asserted numerically). The reconciler runs in freerouter's process now — if
  a stream outlived the TTL, the reconciler would refund the in-flight reservation, its later Settle
  hits ErrReservationNotFound, and the request bills **$0**. TTL must be read live from the library.
- **Money:** `int64` micro-USD (1 USD = 1e6 µUSD). ETag CAS on every balance mutation (retry ≤3,
  jittered); fail-closed on store unavailability during pre-decrement. `Credit` = read→AddBalance under
  CAS, the single deposit primitive behind both TopUp (test funds) and AccrueProviderEarning (a
  provider's growing sub-wallet balance IS the accrual — freerouter holds no earning ledger).
- **Pricing:** `Price{Input,Output,CacheRead,CacheWrite PerMTok}`; CostUSD = Σ tokens×perMTok/1e6.
  Catalog supplies prices via PriceSource; freerouter computes no price. Estimate over-covers, Settle
  refunds the diff. Exact µUSD match asserted.
- **Credentials:** operator-root map + per-account BYO map; resolve() walks up the tree, first BYO up
  the tree wins else operator-root, else ErrNoCredential (502). Secret materializes ONLY at egress;
  no read path returns a BYO secret (C-19). Operator config (creds+prices) is not persisted — re-seeded
  at boot from freerouter's env.
- **Usage:** Settle writes a UsageEvent (SafeMeter swallows record errors so metering never fails the
  request). Generation/Usage read back scoped to the tenant's own account, newest-first. Durable
  backends read events back after restart.
- **Errors→HTTP:** `MeterError{Status,Sentinel,Err}` with `Unwrap()[]error`; HTTPStatus:
  Unauthorized→401, Insufficient→402, NotFound→404, NoCredential→502, else 500.
- **Restart durability:** reopening the same DSN reads all tenants/keys/balances/reservations/usage
  back + refunds expired holds. Proven by `internal/metertest/durability*_test.go` (SQLite+Postgres).

## 2. Keep vs drop
Seam imports 8 forge internals (account, auth, billing, identity, meter, ratelimit + sqlitestore/
pgstore/tablestore). KEEP the slim capability the seam actually calls; DROP the grab-bag:
- **account→`tenant`:** keep Get/Create/ResolveBillingAccount/IsDisabled + stores. Drop multi-pool
  hooks, KeyPrefix, Sovereignty, SubscriptionRef, ExternalRef, admin List/Update/Enable/Disable.
- **billing→`ledger`:** keep single-pool BalanceRecord/Store, BalanceLimiter (PreDecrement/Adjust/
  Refund/LoadReservations/Expired), ReservationStore, Reconciler+DefaultReservationTTL, UsageQuery.
  Drop audit/polar_webhook/product/pricing/price_resolver/rollup/report/credit_*/idempotency and the
  **entire multi-pool path** (freerouter only ever inits single-pool — dead weight).
- **identity+auth→`identity`** (merged): keep KeyRecord(slim)/Role/IdentityResolver/KeyStore/
  APIKeyResolver/HashToken/ValidateKeyFormat/AccountChecker. Drop OIDC, HTTP middleware, endpoint→role
  authz, MultiResolver, and key fields Sovereignty/RPM/TPM/AllowedModels.
- **ratelimit→`budget`:** keep SpendingLimiter+SpendingStore + USDToMicro/MicroToUSD. Drop RPM/TPM.
- **meter→`usage`:** keep UsageEvent(slim)/Meter/SafeMeter/MemoryMeter. Drop campfire/snapshot/headers/RPT.
- **types/catalog/translate/alias/sovereignty/provider/handler:** all dropped (not imported by meterlib).

## 3. Package layout — top-level `metering/` (NOT internal/), for clean extraction
```
metering/            public package == today's meterlib surface (the ONLY thing freerouter imports)
  meter.go runtime.go dev.go types.go price.go credential.go money.go
  internal/
    tenant/  ledger/  identity/  budget/  usage/     domain logic + memory fixtures
    store/
      sql/     ONE database/sql impl for sqlite+postgres, parameterized by a Dialect
               (placeholder ?/$n, lock clause, reservation-claim form, DDL dialect)
      table/   Azure Table Storage impl (server ETags, no txn, no-op Close = scale-to-zero)
      memory/  fixture only
```
Domain pkgs own records/interfaces/logic; store pkgs implement domain interfaces; `metering` wires a
chosen store into `*Meter` mirroring meterlib 1:1. No cycles. Domain-neutral renames
(account→tenant, billing→ledger, ratelimit→budget, meter→usage) mark this as our generic factoring,
not a verbatim forge lift. Extraction guard: `metering/` may import only stdlib + storage drivers,
never `github.com/3dl-dev/freerouter/...` — enforced by CI import-lint (§6).

## 4. Seam adaptation = one-line-per-alias repoint (no new shim)
`internal/meter/seam.go` today aliases `meterlib.<T>` and asserts `var _ Meter = (*meterlib.Meter)(nil)`.
Only the import path changes to `github.com/3dl-dev/freerouter/metering` (`meterlib.`→`metering.`). The
zero-shim compile proof still holds because the new library reproduces the surface exactly. Direct
importers (gateway.go, gateway/config.go, provision/dev.go, descstore/descstore.go, catalog/catalog.go,
cmd/e2egateway, all tests) change only the import path + identifier — a mechanical swap the compiler
and full suite validate.

## 5. Storage
Same 3 durable backends; memory is fixture-only. All implement the SAME domain interfaces, so the seam
treats them uniformly.
- **store/sql (SQLite+Postgres unified):** forge's two stores are line-for-line parallel; differences
  are placeholder (`?`/`$n`), locked reads (`FOR UPDATE` on pg), reservation claim (read-delete-in-tx
  vs `DELETE…RETURNING`), DDL dialect. Factor a small `Dialect` and write the stores ONCE — the biggest
  "our factoring" win (~2×1300 lines → one impl + two ~40-line dialects). ETag = stringified integer
  `version` bumped in-txn; `LoadAndDelete` = atomic reservation claim; SQLite `MaxOpenConns=1`+`_txlock=immediate`.
- **store/table (Azure):** stateless HTTP, server-native ETags (If-Match→412), no txn, no-op Close,
  CreateTable-ignore-409. Same TOCTOU/CAS semantics over a different primitive.
`Open` switches on Backend, wires the store set, runs LoadReservations for crash recovery. `descstore`
+ `catalog` repoint `meterlib.Backend/Price/PriceSource` → `metering.*` (same shapes); descstore keeps
its own tables in the same DSN beside the metering tables.

## 6. Extraction boundary (forge-2.0-ready = checkable invariants)
1. **No import of `github.com/3dl-dev/freerouter/...` under `metering/`** — CI lint: `go list -deps
   ./metering/... | grep freerouter` empty. THE extraction gate.
2. No freerouter vocabulary (adapter/catalog/descstore/routing) leaks in; library knows only tenants/
   balances/reservations/budgets/prices/credentials/usage. "vendor" is an opaque string key.
3. Config injected, never global; library reads no env, persists no operator config.
4. Storage behind interfaces; drivers (sqlite/pgx/aztables) isolated to store/*.
5. Public surface is the whole contract; domain pkgs are library-internal, freely restructurable.
6. Money is int64 µUSD + ETag-CAS everywhere.
Extraction = subtree-filter `metering/`, rename module path, `go mod tidy`.

## 7. Build plan (ordered; steps 1-4 additive/safe on main, step 5 flips the switch)
**Baseline first:** full suite green on the current linked meterlib (incl. pg/table durability) = the target.
1. **Core library on memory fixture (the pivot):** metering public pkg + domain pkgs + memory stores +
   Dev/NewInMemoryDev + price/credential/money. Whole seam algorithm over memory. Test bar: port
   `internal/meter/seam_test.go` verbatim (import swap only) — all 5 pass; + lifecycle units
   (overestimate-refund, underestimate-charge, TTL-expiry refund, LoadAndDelete double-settle guard,
   BYO-over-operator precedence, "none"-provider bypass, C-18 numeric assertion).
2. **SQLite backend:** store/sql + Dialect + SQLite dialect; Open(SQLite)+LoadReservations. Test bar:
   port `metertest/durability_test.go` + expired-hold-refund-on-Open recovery.
3. **Postgres backend:** same store/sql, pg dialect. Test bar: port `metertest/durability_pg_test.go`
   (dockerized) + concurrent-CAS (N goroutines vs one terminus; no oversell, exactly-once settle).
4. **Azure Table backend:** store/table over aztables. Test bar: Azurite durability restart + ETag-412
   retry + reservation conditional-delete race.
5. **frmeter swap + drop forge dep (ACCEPTANCE GATE):** repoint seam + every importer + go.mod (delete
   the require + replace); `go mod tidy`. Test bar: `go build ./...`; `go list -deps ./... | grep
   3dl-dev/forge` returns NOTHING (severed, reproducible off-machine); ENTIRE suite green (unit +
   conformance + all 3 durability backends + gateway boot + the §6.1 import-lint). Only step allowed to
   touch freerouter files outside `metering/`.

## Decisions taken (conductor, reversible, flagged)
- **Drop multi-pool balance** — freerouter never inits pools; dead in this codebase; re-addable behind
  the same BalanceStore interface for forge 2.0 without a seam change.
- **Retain `Balance.Pools map[string]int64` (always nil)** — keeps the value shape byte-identical to
  meterlib.Balance so the frmeter alias stays compatible. freerouter never reads `.Pools`.
