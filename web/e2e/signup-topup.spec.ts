import { expect, test } from "@playwright/test";

// ─────────────────────────────────────────────────────────────────────────────
// SELF-SERVE ONBOARDING (freerouter-ecb), automated end-to-end in a REAL browser.
//
// A fresh visitor — holding NO key — self-provisions a nested tenant, tops up TEST
// funds, and spends them on a real metered chat. Nothing is mocked at the meter
// boundary: cmd/e2egateway wires the LINKED forge dev meter + a provisioner over the
// same stores; only the provider upstream is a local mock. The whole loop:
//
//   1. SIGNUP — the visitor switches to "Create account", names a tenant, and the
//      gateway provisions a NESTED forge tenant + mints a key THROUGH the linked meter
//      (POST /api/v1/signup). The visitor lands signed in — the minted key round-tripped
//      through the stateless resolver. freerouter stored no tenant/key to do it.
//   2. WALLET — the new sub-wallet reads EMPTY via GET /api/v1/credits (linked ledger).
//   3. TOP-UP — the visitor credits $5 of TEST funds (POST /api/v1/credits/topup), which
//      writes the linked ledger; GET /api/v1/credits reads $5.000000 back.
//   4. DRAW-DOWN — a metered chat through the onboarded adapter debits THIS tenant's own
//      sub-wallet, and the balance drops to $4.999988. Every number comes FROM forge.
//
// This proves the 0.2 marketplace-onboarding outcome: a stranger becomes a funded,
// metered tenant with no operator in the loop and no real payment.
// ─────────────────────────────────────────────────────────────────────────────

// The routable model id the ONBOARDED Groq adapter exposes (matches cmd/e2egateway).
const ONBOARDED_MODEL = "groq/llama-3.3-70b-versatile";
// The mock Groq upstream's deterministic reply (cmd/e2egateway/vendor.go).
const VENDOR_REPLY = "pong from the onboarded groq vendor";

test("self-serve: a fresh visitor signs up, tops up test funds, and spends them", async ({ page }) => {
  // ── 1. SIGNUP: a new visitor self-provisions a nested tenant + key. ──
  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");

  await page.getByTestId("tab-signup").click();
  await page.getByTestId("signup-name").fill("Playtest Co");
  await page.getByTestId("signup-submit").click();

  // The key is minted and shown ONCE on a deliberate reveal step — the visitor must capture
  // it before continuing (it is stored only as a hash, so there is no second chance). Assert
  // the full plaintext key is actually rendered, then continue past the reveal.
  await expect(page.getByTestId("signup-key")).toBeVisible();
  await expect(page.getByTestId("signup-key")).not.toBeEmpty();
  await page.getByTestId("signup-continue").click();

  // Continue resolves the minted key through the linked meter and lands the visitor in a
  // resolved tenant context — the account id carries the name slug the gateway provisioned.
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();
  await expect(page.getByTestId("tenant-badge")).toContainText("tenant tenant-playtest-co");

  // ── 2. WALLET: the fresh sub-wallet reads empty from the linked ledger. ──
  await page.getByRole("button", { name: "Usage" }).click();
  await expect(page.getByTestId("wallet-balance")).toContainText("$0.000000");

  // ── 3. TOP-UP: credit $5 of TEST funds; the balance re-reads from GET /credits. ──
  await page.getByTestId("topup-amount").fill("5");
  await page.getByTestId("topup-submit").click();
  await expect(page.getByTestId("wallet-balance")).toContainText("$5.000000");

  // ── 4. DRAW-DOWN: spend the test funds on a real metered chat through the onboarded
  //       adapter; the tenant's OWN sub-wallet is debited by the settled cost. ──
  await page.getByRole("button", { name: "Chat" }).click();
  await expect(page.getByTestId("chat-playground")).toBeVisible();
  await expect(page.getByTestId("chat-model")).toHaveValue(ONBOARDED_MODEL);

  await page.getByTestId("chat-prompt").fill("say hello");
  await page.getByTestId("chat-send").click();

  const reply = page.getByTestId("chat-reply");
  await expect(reply).toBeVisible();
  await expect(reply).toContainText(VENDOR_REPLY);

  // The settled cost (11 prompt × $0.59/MTok + 7 completion × $0.79/MTok = $0.000012) and
  // the debited balance ($5.000000 → $4.999988) both come from the linked ledger.
  await expect(page.getByTestId("usage-cost")).toContainText("$0.000012");
  await expect(page.getByTestId("usage-tokens")).toContainText("11 + 7");
  await expect(page.getByTestId("usage-balance")).toContainText("$4.999988");

  // The Usage tab reads the drawn-down balance straight from GET /credits.
  await page.getByRole("button", { name: "Usage" }).click();
  await expect(page.getByTestId("wallet-balance")).toContainText("$4.999988");
});
