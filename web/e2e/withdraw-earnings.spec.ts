import { expect, test } from "@playwright/test";

// ─────────────────────────────────────────────────────────────────────────────
// WITHDRAW EARNINGS — provider payout OUT (payment-payout §2, outcome 12,
// freerouter-f0e), automated end-to-end in a REAL browser.
//
// The supply-side front door for a provider to withdraw its accrued earnings. Nothing at
// the money seam is mocked beyond the Polar transfer CLIENT: cmd/e2egateway wires the REAL
// RequireProvider-gated payout endpoint, the REAL crash-safe pay.Orchestrator, and the
// REAL Disburse ledger leg over the linked meter. Only the external transfer is the in-repo
// FakePayoutClient, exactly as the design reserves the real Polar transfer to operator
// go-live. The seeded provider carries an accrued $3.00 sub-wallet balance and a pre-set
// payout destination.
//
//   1. WITHDRAW — a provider signs in, sees its accrued balance, clicks "Withdraw earnings";
//      the app POSTs /api/v1/payouts and renders the returned payout record's PAID status.
//      The disburse leg decremented the accrued balance to zero.
//   2. GATED — a non-provider consumer never sees the Provider surface, so the withdraw
//      affordance is absent (the server RequireProvider gate is the real authority).
//   3. DEGRADE-CLEAN — a 503 (payouts unconfigured, operator-reserved go-live) renders a
//      clean "payouts not available yet" state, never a raw error.
// ─────────────────────────────────────────────────────────────────────────────

// The seeded PROVIDER-flagged keys the harness mints (cmd/e2egateway/payment.go). The primary
// is drained by the happy-path withdraw; a second, always-funded provider backs the 503 spec.
const PAYOUT_PROVIDER_KEY = "forge-sk-33333333333333333333333333333333";
const PAYOUT_503_PROVIDER_KEY = "forge-sk-44444444444444444444444444444444";
// The seeded CONSUMER key (dev-1) — not provider-flagged.
const CONSUMER_KEY = "forge-sk-0123456789abcdef0123456789abcdef";

test("withdraw-earnings: a provider withdraws accrued earnings and sees the paid status", async ({
  page,
}) => {
  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");

  // Sign in as the seeded provider (accrued $3.00, destination pre-set).
  await page.getByTestId("key-input").fill(PAYOUT_PROVIDER_KEY);
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();
  await expect(page.getByTestId("provider-badge")).toBeVisible();

  // ── 1. WITHDRAW: the Provider tab shows the accrued balance + the withdraw affordance. ──
  await page.getByRole("button", { name: "Provider" }).click();
  await expect(page.getByTestId("provider-earnings")).toBeVisible();
  await expect(page.getByTestId("earnings-balance")).toContainText("$3.000000");

  const payoutReq = page.waitForRequest(
    (r) => r.url().includes("/api/v1/payouts") && r.method() === "POST",
  );
  await page.getByTestId("withdraw-submit").click();
  await payoutReq;

  // The payout record renders its terminal PAID status and the withdrawn amount; the disburse
  // leg decremented the accrued balance to zero (read back from the linked ledger).
  await expect(page.getByTestId("payout-status")).toContainText("paid");
  await expect(page.getByTestId("payout-amount")).toContainText("$3.000000");
  await expect(page.getByTestId("payout-transfer")).toContainText("tr-");
  await expect(page.getByTestId("earnings-balance")).toContainText("$0.000000");
});

test("withdraw-earnings: a non-provider never sees the withdraw affordance", async ({ page }) => {
  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");

  // A plain consumer signs in — no provider marker.
  await page.getByTestId("key-input").fill(CONSUMER_KEY);
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();

  // No Provider tab, so the earnings/withdraw surface is unreachable (the server-side
  // RequireProvider gate is the actual authority; the UI simply never renders it).
  await expect(page.getByTestId("tab-provider")).toHaveCount(0);
  await expect(page.getByTestId("provider-earnings")).toHaveCount(0);
  await expect(page.getByTestId("withdraw-submit")).toHaveCount(0);
});

test("withdraw-earnings: a 503 (payouts unconfigured) shows the clean not-available state", async ({
  page,
}) => {
  // Force the payout endpoint to the degrade-clean 503 the gateway returns when no payout
  // client is configured (real Polar payout is operator-reserved go-live).
  await page.route("**/api/v1/payouts", (route) =>
    route.fulfill({
      status: 503,
      contentType: "application/json",
      body: JSON.stringify({ error: { code: 503, message: "payouts not configured" } }),
    }),
  );

  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");

  // A funded provider (distinct from the drained one) so the withdraw button is enabled.
  await page.getByTestId("key-input").fill(PAYOUT_503_PROVIDER_KEY);
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();

  await page.getByRole("button", { name: "Provider" }).click();
  await expect(page.getByTestId("provider-earnings")).toBeVisible();
  await expect(page.getByTestId("earnings-balance")).toContainText("$3.000000");

  await page.getByTestId("withdraw-submit").click();
  await expect(page.getByTestId("payout-unavailable")).toBeVisible();
});
