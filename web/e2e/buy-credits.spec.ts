import { expect, test } from "@playwright/test";

// ─────────────────────────────────────────────────────────────────────────────
// BUY CREDITS — real payment IN via Polar hosted checkout (payment-payout §1,
// outcome 6, freerouter-f0e), automated end-to-end in a REAL browser.
//
// The consumer front door for topping up a wallet with a card. Nothing at the money
// seam is mocked beyond the Polar hosted-checkout CLIENT: cmd/e2egateway wires the REAL
// checkout endpoint (stamps the caller's billing terminus), the REAL webhook receiver
// (real HMAC verify), and the REAL CreditWallet seam over the linked meter. Only the
// external "open a Polar checkout" call is faked, returning a harness-served mock hosted
// page; that page signs a genuine order.created webhook server-side (as Polar would) and
// posts it to the real receiver, then returns to the app. The whole loop:
//
//   1. SIGN UP — a fresh visitor self-provisions a nested tenant (own billing terminus, $0).
//   2. BUY — clicks "Buy credits"; the app POSTs /api/v1/credits/checkout and redirects the
//      tab to the (mock) Polar hosted checkout URL the endpoint returned.
//   3. PAY — completes payment on the mock page; the harness credits the wallet through a
//      real signed webhook, then returns the browser to the app's success_url.
//   4. RECONCILE — the app resumes into "payment processing…", polls GET /credits, and the
//      wallet reflects the +$5.00 purchase. Every number comes FROM the linked ledger.
//
// A second test proves the degrade-clean 503 (Polar unconfigured) renders a clean
// "credit purchase not available" state, never a raw error.
// ─────────────────────────────────────────────────────────────────────────────

test("buy-credits: a tenant buys credits and the wallet reflects the purchase", async ({ page }) => {
  // ── 1. SIGN UP: a fresh visitor self-provisions a nested tenant (own terminus, $0). ──
  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");

  await page.getByTestId("tab-signup").click();
  await page.getByTestId("signup-name").fill("Buyer Co");
  await page.getByTestId("signup-submit").click();
  // Capture the one-time key on the reveal step, then continue into the shell.
  await page.getByTestId("signup-continue").click();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();

  await page.getByRole("button", { name: "Usage" }).click();
  await expect(page.getByTestId("wallet-balance")).toContainText("$0.000000");

  // ── 2. BUY: the app calls the checkout endpoint and navigates to the (mock) checkout URL. ──
  const checkoutReq = page.waitForRequest(
    (r) => r.url().includes("/api/v1/credits/checkout") && r.method() === "POST",
  );
  await page.getByTestId("buy-credits-submit").click();
  await checkoutReq;
  await expect(page).toHaveURL(/\/e2e\/polar\/checkout/);
  await expect(page.getByTestId("mock-checkout-amount")).toContainText("Pay $5.00");

  // ── 3. PAY: complete payment on the mock hosted page → real signed webhook credits the
  //       wallet server-side → the browser returns to the app's success_url. ──
  await page.getByTestId("mock-pay").click();

  // ── 4. RECONCILE: the app resumes into processing and the wallet reflects +$5.00. ──
  await expect(page.getByTestId("wallet-balance")).toContainText("$5.000000");
  await expect(page.getByTestId("checkout-received")).toBeVisible();
});

test("buy-credits: a 503 (Polar unconfigured) shows the clean unavailable state", async ({ page }) => {
  // Force the checkout endpoint to the degrade-clean 503 the gateway returns when no Polar
  // access token is configured — the UI must render a clean unavailable state, not a raw error.
  await page.route("**/api/v1/credits/checkout", (route) =>
    route.fulfill({
      status: 503,
      contentType: "application/json",
      body: JSON.stringify({ error: { code: 503, message: "checkout unavailable" } }),
    }),
  );

  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");

  await page.getByTestId("tab-signup").click();
  await page.getByTestId("signup-name").fill("Nopay Co");
  await page.getByTestId("signup-submit").click();
  // Capture the one-time key on the reveal step, then continue into the shell.
  await page.getByTestId("signup-continue").click();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();

  await page.getByRole("button", { name: "Usage" }).click();
  await page.getByTestId("buy-credits-submit").click();

  await expect(page.getByTestId("buy-credits-unavailable")).toBeVisible();
  // No redirect happened — the app stayed on the Usage surface.
  await expect(page.getByTestId("usage-wallet")).toBeVisible();
});
