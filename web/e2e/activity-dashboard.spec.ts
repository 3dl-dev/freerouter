import { expect, test } from "@playwright/test";

// ─────────────────────────────────────────────────────────────────────────────
// THE 0.2 ACTIVITY DASHBOARD DEMO (freerouter-20b), automated end-to-end in a REAL
// browser against REAL services — nothing mocked at the meter boundary (only the
// provider upstream is a local mock, exactly as production egresses to a real Groq).
//
// Beyond the 0.1 single-request usage view, this drives the richer Activity/history
// dashboard: the tenant runs SEVERAL metered chats, then the Usage tab's Activity feed
// lists every generation (model, tokens, per-request cost, time) and a running spend
// total — and every number is READ from the linked forge ledger via GET /usage. The
// dashboard stores nothing; freerouter derives nothing.
//
// GROUND-SOURCE PROOF: the sum of the listed per-request settled costs equals the
// wallet debit. The activity tenant starts at $5.000000 on its OWN billing terminus
// (isolated from op-root so this spec is order-independent); after N identical metered
// chats the Activity total == N × settled-cost, and the wallet balance == start − total.
// ─────────────────────────────────────────────────────────────────────────────

// Seeded forge Bearer key on the dedicated activity leaf (matches cmd/e2egateway).
const ACTIVITY_KEY = "forge-sk-22222222222222222222222222222222";

// The routable model id the ONBOARDED Groq adapter exposes — the same one dogfood-chat
// drives, so each completion routes groq-adapter → mock upstream and meters through the seam.
const ONBOARDED_MODEL = "groq/llama-3.3-70b-versatile";

// The mock Groq upstream's deterministic reply — seeing it proves the completion egressed
// through the onboarded adapter to the (mock) groq vendor.
const VENDOR_REPLY = "pong from the onboarded groq vendor";

// The mock vendor's fixed token counts (cmd/e2egateway/vendor.go) and the operator list
// price registered on the linked meter (main.go listPrice: $0.59/MTok in, $0.79/MTok out):
//   11 prompt × $0.59/M + 7 completion × $0.79/M = $0.00001202 → displayed $0.000012.
const PER_CHAT_COST = "$0.000012";
const CHAT_COUNT = 3;
// Three identical chats: total spend = 3 × $0.00001202 = $0.00003606 → $0.000036.
const TOTAL_SPEND = "$0.000036";
// Wallet debit: the tenant started at $5.000000; balance == start − total spend.
// Each chat debits 12 µUSD (USDToMicro(0.00001202)); 3 × 12 = 36 µUSD → $4.999964.
const BALANCE_AFTER = "$4.999964";

test("0.2 activity: dashboard lists every metered chat and totals to the wallet debit", async ({ page }) => {
  // ── Sign in as the dedicated activity tenant (isolated billing terminus). ──
  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");
  await page.getByTestId("key-input").fill(ACTIVITY_KEY);
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();
  await expect(page.getByTestId("tenant-badge")).toContainText("tenant activity-e2e");

  // ── Run several metered chats through the onboarded adapter. Each streams the mock
  //    vendor's reply and settles into THIS tenant's forge sub-wallet at egress. ──
  await page.getByRole("button", { name: "Chat" }).click();
  await expect(page.getByTestId("chat-playground")).toBeVisible();
  await expect(page.getByTestId("chat-model")).toHaveValue(ONBOARDED_MODEL);

  for (let i = 0; i < CHAT_COUNT; i++) {
    await page.getByTestId("chat-prompt").fill(`activity ping ${i}`);
    await page.getByTestId("chat-send").click();
    // The reply is cleared at send-start, so waiting for the vendor's exact content confirms
    // THIS request completed; the enabled send button confirms the stream finished (settled).
    await expect(page.getByTestId("chat-reply")).toContainText(VENDOR_REPLY);
    await expect(page.getByTestId("chat-send")).toBeEnabled();
  }

  // ── Open the Usage tab: the Activity feed lists every generation from the linked ledger. ──
  await page.getByRole("button", { name: "Usage" }).click();
  const feed = page.getByTestId("activity-feed");
  await expect(feed).toBeVisible();

  // One row per metered chat — the generation history read from forge (GET /usage).
  const rows = feed.getByTestId("activity-row");
  await expect(rows).toHaveCount(CHAT_COUNT);

  // Every row carries the ledger's per-request model / tokens / cost — freerouter computes none.
  for (let i = 0; i < CHAT_COUNT; i++) {
    const row = rows.nth(i);
    await expect(row.getByTestId("activity-model")).toContainText(ONBOARDED_MODEL);
    await expect(row.getByTestId("activity-tokens")).toContainText("11 + 7");
    await expect(row.getByTestId("activity-cost")).toContainText(PER_CHAT_COST);
  }

  // ── The running total spend is the SUM of the listed settled costs… ──
  await expect(feed.getByTestId("activity-total")).toContainText(TOTAL_SPEND);

  // ── …and it matches the wallet debit: the sub-wallet balance is start − total spend,
  //    read straight from the linked ledger (GET /credits). Sum(settled) == wallet debit. ──
  await expect(page.getByTestId("wallet-balance")).toContainText(BALANCE_AFTER);
});
