import { expect, test, type Page } from "@playwright/test";

// ─────────────────────────────────────────────────────────────────────────────
// NO LEAKED 'forge' VOCABULARY (freerouter-80fb), driven end-to-end in a REAL browser.
//
// The backend severed the external forge dependency (metering now lives in-repo,
// behind the unchanged internal seam) — but the SPA's copy must not narrate "forge"
// to end users either. This spec signs in through a FRESH self-provisioned tenant
// (isolated from every other spec's seeded key/balance) and walks the landing,
// catalog, chat, and provider surfaces, asserting the rendered text never says
// "forge" ANYWHERE. Keys now mint as `fr-sk-` (commit 4f489e6), so there is no longer
// any forge-prefixed value on the product surface — the earlier `forge-sk-` placeholder
// exception is gone, and the sign-in placeholder is asserted to read `fr-sk-…` below.
// ─────────────────────────────────────────────────────────────────────────────

// The routable catalog model both this harness and discovery.spec.ts key off of — used
// only to open a catalog DETAIL view (a pure read; browsing never spends the tenant's
// wallet), so this spec never perturbs balances another spec asserts against.
const CATALOG_MODEL = "groq/llama-3.3-70b-versatile";

// assertNoForgeCopy reads the whole page's rendered text and fails if "forge" appears
// anywhere. Minted keys now carry the `fr-sk-` prefix (no "forge" substring), so no
// stripping is needed — any stray "forge" (copy, a mis-typed comment artifact, a leftover
// label, or a regressed key prefix) fails the assertion outright.
async function assertNoForgeCopy(page: Page, surface: string): Promise<void> {
  const bodyText = await page.locator("body").innerText();
  expect(bodyText.toLowerCase(), `leaked "forge" copy on the ${surface} surface`).not.toContain("forge");
  // No competitor-brand co-opting: "OpenRouter" must never appear in rendered product copy.
  expect(bodyText.toLowerCase(), `leaked "OpenRouter" copy on the ${surface} surface`).not.toContain("openrouter");
}

test("no user-visible 'forge' copy on landing, catalog, chat, or provider surfaces", async ({ page }) => {
  // ── LANDING (unauthenticated): all three auth-mode tabs, without submitting. ──
  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");

  // Sign-in tab — the placeholder shows the freerouter key shape, never a forge prefix.
  await expect(page.getByTestId("key-input")).toHaveAttribute("placeholder", "fr-sk-…");
  await assertNoForgeCopy(page, "landing / sign-in");

  await page.getByTestId("tab-signup").click();
  await assertNoForgeCopy(page, "landing / create-account");

  await page.getByTestId("tab-become-provider").click();
  await assertNoForgeCopy(page, "landing / become-a-provider");

  // ── SIGNUP: self-provision a FRESH, isolated tenant (no shared seeded key). ──
  await page.getByTestId("tab-signup").click();
  await page.getByTestId("signup-name").fill("Copy Vocab Audit");
  await page.getByTestId("signup-submit").click();
  // The one-time key is revealed for capture; continue past it into the shell.
  await expect(page.getByTestId("signup-key")).toBeVisible();
  await page.getByTestId("signup-continue").click();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();

  // Overview tab: tenant context card + (for a fresh, non-provider tenant) the
  // "Sell your inference" become-provider card.
  await assertNoForgeCopy(page, "overview");

  // ── CATALOG: list + a model's detail view. ──
  await page.getByRole("button", { name: "Catalog" }).click();
  await expect(page.getByTestId("catalog-view")).toBeVisible();
  await assertNoForgeCopy(page, "catalog list");

  const modelCard = page.locator(`[data-testid="catalog-card"][data-model="${CATALOG_MODEL}"]`);
  await expect(modelCard).toBeVisible();
  await modelCard.click();
  await expect(page.getByTestId("catalog-detail")).toHaveAttribute("data-model", CATALOG_MODEL);
  await assertNoForgeCopy(page, "catalog detail");

  // ── CHAT: the playground's empty state (no prompt sent — this tenant's wallet stays
  //    untouched, exactly like the other read-only browsing specs). ──
  await page.getByRole("button", { name: "Chat" }).click();
  await expect(page.getByTestId("chat-playground")).toBeVisible();
  await assertNoForgeCopy(page, "chat (empty state)");

  // ── PROVIDER: become a provider from the in-shell entry, then the Provider tab. ──
  await page.getByRole("button", { name: "Overview" }).click();
  await expect(page.getByTestId("become-provider-card")).toBeVisible();
  await page.getByTestId("shell-become-provider").click();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();
  await expect(page.getByTestId("provider-badge")).toBeVisible();
  await assertNoForgeCopy(page, "overview (post become-provider)");

  await page.getByRole("button", { name: "Provider" }).click();
  await expect(page.getByTestId("provider-earnings")).toBeVisible();
  await expect(page.getByTestId("provider-onboard")).toBeVisible();
  await assertNoForgeCopy(page, "provider tab");
});
