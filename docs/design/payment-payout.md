# freerouter 0.4 — Real Payment IN + Provider Payout OUT (Polar) (freerouter-9f0)

> Operator decision (2026-08-21): payment/payout GO. Design pass (read-only, grounded in freerouter +
> forge Polar webhook + mallcop-pro checkout). Build is GATED on the metering swap (e9c-959): the
> Provisioner wiring below targets the in-repo `metering/` Runtime, which production code only links
> after the swap. Real Polar creds + real charges/payouts are RESERVED to the operator (go-live tail).

## Boundary (holds)
freerouter ORCHESTRATES Polar (checkout create, webhook verify, payout transfer) and CALLS the meter's
`Credit`/`Debit` — it builds no balance/usage/tenancy table. The idempotency reference + the metering
`Debit` are opaque, domain-neutral (`billingAccountID, amountMicro, reference`) — no Polar/freerouter
vocabulary leaks into `metering/`, so it stays extraction-clean (forge-2.0 seed). The webhook-dedup log
and payout-status record are payment-orchestration artifacts (external-transfer state Polar owns), NOT
the ledger — permitted.

## What exists today
- Test top-up: `POST /api/v1/credits/topup` → `core.handleTopUp` → `Provisioner.TopUp` → `dev.Credit`
  (`metering/runtime.go` `creditBalance`: GetBalance→AddBalance under ETag CAS, 5-retry).
- Provider accrual: `core.accrueProviderEarning` splits settled cost (DefaultOperatorSpread=0.20),
  resolves vendor owner (`descstore.OwnerOf`), `Provisioner.AccrueProviderEarning(ownerAccountID, share)`
  → `dev.Credit(providerAccountID, ...)`. The provider's growing sub-wallet balance IS the accrual.
  No money-OUT primitive exists.
- Money primitives: `Runtime.Credit(billingAccountID, amountMicro)` + `Meter.Balance`. NO Debit.
- Front door: `web/src/api.ts` `topUp`, `web/src/App.tsx` UsageView wallet + test top-up form.

## 1. Payment IN — real wallet top-up via Polar
Flow: signed-in tenant → `POST /api/v1/credits/checkout` (resolve billing terminus via Meter.Balance,
open Polar hosted checkout stamping `metadata.account_id=<terminus>`) → pay → `order.created` webhook →
`POST /api/v1/credits/webhook/polar` (HMAC-verified, unauthenticated) → resolve account_id → credit.

- **Webhook verify** — new `internal/pay/polar` (clean copy of forge's `internal/billing/polar_webhook.go`,
  NOT an import): signed content `"<webhook-id>.<webhook-timestamp>."+body`; HMAC-SHA256 with the
  base64-decoded `POLAR_WEBHOOK_SECRET`; header `webhook-signature` space-separated `v1,<b64>` (hmac.Equal
  any); 300s timestamp tolerance. Act only on `order.created` (never credit before capture). Amount:
  `data.amount` cents × 10_000 = µUSD (1:1). Target = `metadata.account_id` freerouter stamped.
- **Idempotency (recommended):** add an opaque `reference string` to the metering deposit primitive so the
  ledger enforces once-only INSIDE the CAS txn (`reference="polar:<webhook-id>:order.created"`). Generic →
  extraction-clean; freerouter stands up NO dedup table. Alternative (if metering must not change): a
  freerouter `internal/pay/idempotency` log (payment artifact, not ledger) — but the reference-keyed
  primitive is preferred because it's money (atomic check+credit).
- **Provisioner seam addition:** `CreditWallet(ctx, billingAccountID, amountMicro, reference) (Balance,
  error)` (webhook has an account id, not a TenantRef — mirrors AccrueProviderEarning) → `Runtime.Credit`.
- **Checkout:** `PolarCheckoutClient` seam (port mallcop `createPolarCheckout`: `POST {apiBase}/v1/checkouts/`
  Bearer `POLAR_ACCESS_TOKEN`, `{products, success_url, metadata, customer_email}`).

## 2. Payment OUT — provider disbursement
- **New metering primitive `Runtime.Debit(ctx, billingAccountID, amountMicro, reference)`** — inverse of
  Credit: floored CAS subtract (mirrors `creditBalance`), REFUSES below-zero (payout ≤ accrued balance;
  `ErrBalanceDepleted`), reference-idempotent. Needs store-level floored `ledger.BalanceStore.SubtractBalance`
  (keep "never negative" in the STORE, not the caller). Generic vocabulary only → extraction-clean.
- **Provisioner seam:** `Disburse(ctx, providerAccountID, amountMicro, reference)` → `Runtime.Debit`
  (ledger leg only; provider accounts are their own terminus, so accountID is the balance key).
- **Polar transfer seam (freerouter-owned, NOT on Provisioner):** `internal/pay/polar`
  `PayoutClient.Transfer(ctx, destinationAccount, amountMicro, idempotencyKey) (transferID, error)`.
- **Orchestrator `POST /api/v1/payouts`** (RequireProvider): payout record `payout-<rand>` status pending
  → `Disburse(reference=payout-id)` (decrement first, authoritative, idempotent) → `Transfer(idempotencyKey=
  payout-id)` → mark paid; on transfer failure `CreditWallet(reference=payout-id:refund)` restore + mark
  failed (reserve→settle→refund discipline). Payable = provider's current sub-wallet balance.

## 3. Config (degrade-clean when unset, per forge main.go pattern)
`POLAR_ACCESS_TOKEN`, `POLAR_API_BASE`/`POLAR_SANDBOX_API_BASE`, `POLAR_SANDBOX_ACCESS_TOKEN`,
`POLAR_WEBHOOK_SECRET` (base64), `CHECKOUT_SUCCESS_URL`, provider payout-destination (connected-account id).
Buildable+testable NOW behind the Polar client/webhook/transfer SEAMS (fakes + known test secret + sandbox
optional). RESERVED to operator: real creds, real webhook secret, real charges (IN go-live), real money
leaving to a provider connected account (OUT go-live), the provider connect flow.

## 4. Ordered build outcomes (IN before OUT; each ships tests that RUN)
Payment-IN (buildable now; go-live tail reserved):
1. metering: reference-keyed idempotent `Credit` (+ generic ledger idempotency guard).
2. Provisioner `CreditWallet` + DevProvisioner impl.
3. `internal/pay/polar` webhook verify + parse (golden vectors: good/bad-sig/stale/missing; order.created
   parsed, checkout.created ignored).
4. `POST /api/v1/credits/webhook/polar` receiver → CreditWallet (credit-once, replay=200 no double, bad
   sig 400, >1MB 413).
5. `POST /api/v1/credits/checkout` + `PolarCheckoutClient` seam (fake returns URL, metadata carries terminus).
6. Web "Buy credits" → checkout redirect → poll /credits (e2e vs Polar mock).
Payment-OUT (buildable now; go-live tail reserved):
7. metering: `Runtime.Debit` + store `SubtractBalance` (floored CAS, below-zero refused, idempotent).
8. Provisioner `Disburse` + DevProvisioner impl.
9. `internal/pay/polar` `PayoutClient` seam + fake.
10. Payout orchestrator + `POST /api/v1/payouts` (Debit→Transfer→refund-on-fail; no double-pay).
11. Provider payout-destination store (stub; real connect reserved).
12. Web provider "Withdraw earnings".
Serial spine: 1→2→(3,4)→5→6 ; 7→8→9→10→(11,12).

## Flagged gaps (prereqs for real 0.4 disbursement; consistent w/ two-sided-supply §3.3)
(a) reference-keyed idempotency on the metering deposit primitive; (b) store-level floored Debit/
SubtractBalance; (c) no storage today for a provider's payout destination.
