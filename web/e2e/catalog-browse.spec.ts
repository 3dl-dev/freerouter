import { expect, test } from "@playwright/test";

// ─────────────────────────────────────────────────────────────────────────────
// THE 0.2 DEMAND-SIDE DEMO (freerouter-a3d), automated end-to-end in a REAL browser.
//
// A signed-in tenant browses the marketplace model CATALOG — read live from the real
// gateway catalog (GET /models), no freerouter catalog table — finds a model, opens its
// detail, and launches a chat with it that meters into the linked ledger. The catalog it
// browses INCLUDES a vendor onboarded AT RUNTIME earlier in the same browser session, with
// that vendor's REAL (non-zero) list pricing — proving the catalog is built from the
// registered adapters' descriptors (incl. runtime-onboarded ones), not a static table.
//
// Nothing is mocked at the meter boundary: the harness (cmd/e2egateway) wires the REAL
// onboarding service + gate + durable descriptor store, and the REAL linked SQLite meter.
// The only stand-ins are the descriptor GENERATOR (deterministic fake) and the vendor
// UPSTREAM (a local mock) — exactly as the always-green onboardsvc test establishes.
//
//   1. RUNTIME-ONBOARD a vendor (supply side) so its model — with real pricing — is live
//      in the catalog. This is what makes the browse assertion "real pricing, real vendor".
//   2. BROWSE as a fresh consumer: open Catalog, see the seeded + onboarded models, FILTER
//      to the onboarded one, confirm its REAL per-M pricing renders from GET /models.
//   3. DETAIL: open the model-detail view (oracle §2.2) — pricing, context, provider.
//   4. LAUNCH: "Try in playground" hands the model to Chat pre-selected; the reply streams
//      from the onboarded upstream and the settled cost debits the consumer's OWN sub-wallet.
//
// Green here + green main ⇒ the 0.2 demand-side browse is cuttable. See docs/dev/e2e.md.
// ─────────────────────────────────────────────────────────────────────────────

// The provider-flagged seeded key (cmd/e2egateway/onboard.go): signing in with it reaches
// the in-app onboarding form as a provider (the supply side).
const PROVIDER_KEY = "fr-sk-11111111111111111111111111111111";

// The pre-seeded (skill-onboarded) groq vendor's model — always in the catalog at boot.
const SEEDED_MODEL = "groq/llama-3.3-70b-versatile";

// The vendor a provider self-onboards at RUNTIME (distinct slug from the seeded groq vendor,
// so seeing it in the catalog proves the runtime onboard, not the boot-time catalog).
const SELF_ONBOARD_SLUG = "acme";
const SELF_ONBOARD_MODEL = "acme/acme-fast-1";
const SELF_ONBOARD_REPLY = "pong from the self-onboarded acme vendor";

// The onboarded model's REAL list price (cmd/e2egateway/onboard.go selfOnboardPricing:
// $0.000001/token prompt, $0.000002/token completion), normalized by the Catalog UI to
// USD per MILLION tokens → $1.00/M input, $2.00/M output. Seeing these exact figures on the
// card + detail proves the catalog rendered the vendor's REAL pricing from GET /models.
const PRICE_IN = "$1.00/M";
const PRICE_OUT = "$2.00/M";

test("0.2 browse: a tenant browses the real catalog, opens a model detail, and launches a metered chat", async ({
  page,
}) => {
  // ── 1. RUNTIME-ONBOARD the acme vendor as a provider, so its model (with real pricing) is
  //       live in the catalog the consumer will browse. (Upsert by slug — order-independent.) ──
  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");

  await page.getByTestId("key-input").fill(PROVIDER_KEY);
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();

  await page.getByRole("button", { name: "Provider" }).click();
  await expect(page.getByTestId("provider-onboard")).toBeVisible();
  await page.getByTestId("onboard-docs-url").fill("https://acme.example/docs");
  await page.getByTestId("onboard-base-url").fill("https://acme.example/v1");
  await page.getByTestId("onboard-key-env").fill("ACME_KEY");
  await page.getByTestId("onboard-secret").fill("sk-acme-provider-secret");
  await page.getByTestId("onboard-submit").click();
  await expect(page.getByTestId("onboard-listed")).toBeVisible({ timeout: 20_000 });

  // ── 2. BROWSE as a fresh, funded consumer (its own sub-wallet, so this spec is
  //       order-independent of the others). ──
  await page.getByRole("button", { name: "Sign out" }).click();
  await page.getByTestId("tab-signup").click();
  await page.getByTestId("signup-name").fill("Catalog Buyer");
  await page.getByTestId("signup-submit").click();
  // Capture the one-time key on the reveal step, then continue into the shell.
  await page.getByTestId("signup-continue").click();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();

  await page.getByRole("button", { name: "Usage" }).click();
  await page.getByTestId("topup-amount").fill("5");
  await page.getByTestId("topup-submit").click();
  await expect(page.getByTestId("wallet-balance")).toContainText("$5.000000");

  // Open the Catalog — the browse surface reads the REAL catalog from GET /models.
  await page.getByRole("button", { name: "Catalog" }).click();
  await expect(page.getByTestId("catalog-view")).toBeVisible();

  // Both the seeded vendor's model and the RUNTIME-onboarded vendor's model are listed —
  // the catalog is built from the registered adapters' descriptors, not a stored table.
  const seededCard = page.locator(`[data-testid="catalog-card"][data-model="${SEEDED_MODEL}"]`);
  const acmeCard = page.locator(`[data-testid="catalog-card"][data-model="${SELF_ONBOARD_MODEL}"]`);
  await expect(seededCard).toBeVisible();
  await expect(acmeCard).toBeVisible();

  // The onboarded vendor's card shows its REAL per-M pricing (from GET /models), not a stub.
  await expect(acmeCard.getByTestId("catalog-card-price")).toContainText(PRICE_IN);
  await expect(acmeCard.getByTestId("catalog-card-price")).toContainText(PRICE_OUT);
  await expect(acmeCard.getByTestId("catalog-card-provider")).toContainText(SELF_ONBOARD_SLUG);

  // Exercise the sort control (name → price) — the browse surface must not break on re-sort.
  await page.getByTestId("catalog-sort").selectOption("price");
  await expect(acmeCard).toBeVisible();

  // ── FILTER to the onboarded model — the seeded model drops out, leaving exactly one. ──
  await page.getByTestId("catalog-filter").fill("acme");
  await expect(acmeCard).toBeVisible();
  await expect(seededCard).toHaveCount(0);
  await expect(page.getByTestId("catalog-count")).toContainText("1 model");

  // ── 3. DETAIL: open the model-detail view (oracle §2.2) and confirm its real pricing +
  //       metadata read from the catalog model object. ──
  await acmeCard.click();
  const detail = page.getByTestId("catalog-detail");
  await expect(detail).toBeVisible();
  await expect(detail).toHaveAttribute("data-model", SELF_ONBOARD_MODEL);
  await expect(page.getByTestId("catalog-detail-price-in")).toContainText(PRICE_IN);
  await expect(page.getByTestId("catalog-detail-price-out")).toContainText(PRICE_OUT);
  await expect(page.getByTestId("catalog-detail-context")).toContainText("8,192");
  await expect(page.getByTestId("catalog-detail-provider")).toContainText(SELF_ONBOARD_SLUG);

  // ── 4. LAUNCH: "Try in playground" hands the model to Chat, PRE-SELECTED. ──
  await page.getByTestId("catalog-launch").click();
  await expect(page.getByTestId("chat-playground")).toBeVisible();
  await expect(page.getByTestId("chat-model")).toHaveValue(SELF_ONBOARD_MODEL);

  // Send a prompt; the reply streams the onboarded upstream's exact content — proving egress
  // routed through the model the consumer picked in the catalog.
  await page.getByTestId("chat-prompt").fill("say hello");
  await page.getByTestId("chat-send").click();
  const reply = page.getByTestId("chat-reply");
  await expect(reply).toBeVisible();
  await expect(reply).toContainText(SELF_ONBOARD_REPLY);

  // The settled cost lands in the linked ledger: 10 prompt × $1/MTok + 5 completion ×
  // $2/MTok = $0.000020, debiting the consumer's OWN sub-wallet ($5.000000 → $4.999980).
  // Every number comes FROM forge; freerouter computes none of it.
  await expect(page.getByTestId("usage-cost")).toContainText("$0.000020");
  await expect(page.getByTestId("usage-tokens")).toContainText("10 + 5");
  await expect(page.getByTestId("usage-balance")).toContainText("$4.999980");
});
