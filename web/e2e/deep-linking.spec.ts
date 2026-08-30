import { expect, test, type Page } from "@playwright/test";

// ─────────────────────────────────────────────────────────────────────────────
// DEEP LINKING (freerouter-837), driven end-to-end in a REAL browser.
//
// Every distinct view in the shell must be a shareable URL and respect the browser
// Back/Forward buttons. This proves, against the real meter-wired harness:
//
//   1. Clicking a tab pushes a URL (/catalog, /chat, /usage, /keys, /settings, and the
//      Catalog sub-views /catalog/providers, /catalog/rankings). The Overview is the root "/".
//   2. Back/Forward walk the visited views — the URL is the single source of truth.
//   3. A hard load of a deep link (a fresh page.goto to /keys) restores the durable session
//      and renders that exact view — i.e. the URL is copy-paste shareable, not just in-app.
// ─────────────────────────────────────────────────────────────────────────────

// The seeded dev-1 leaf key (cmd/e2egateway/main.go). Deep linking is pure navigation — it runs
// no chat and meters nothing, so it never perturbs a wallet another spec asserts a balance against.
const DEV_KEY = "fr-sk-0123456789abcdef0123456789abcdef";

async function signIn(page: Page): Promise<void> {
  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");
  await page.getByTestId("key-input").fill(DEV_KEY);
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();
  // Signed in, the shell opens on the Overview at the root path.
  await expect(page).toHaveURL(/\/$/);
  await expect(page.getByTestId("meter-home")).toBeVisible();
}

test("deep-linking: each tab is its own URL and renders on a hard load", async ({ page }) => {
  await signIn(page);

  // Each top-level tab pushes a distinct, shareable path.
  await page.getByTestId("tab-catalog").click();
  await expect(page).toHaveURL(/\/catalog$/);
  await expect(page.getByTestId("discovery-view")).toBeVisible();

  await page.getByTestId("tab-chat").click();
  await expect(page).toHaveURL(/\/chat$/);
  await expect(page.getByTestId("chat-playground")).toBeVisible();

  await page.getByTestId("tab-keys").click();
  await expect(page).toHaveURL(/\/keys$/);
  await expect(page.getByTestId("keys-view")).toBeVisible();

  await page.getByTestId("tab-settings").click();
  await expect(page).toHaveURL(/\/settings$/);
  await expect(page.getByTestId("settings-view")).toBeVisible();

  // A hard load of a deep link restores the durable session and lands on that exact view —
  // proving the URL is shareable, not merely an in-app breadcrumb. (Sign-in persisted the key.)
  await page.goto("/keys");
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();
  await expect(page).toHaveURL(/\/keys$/);
  await expect(page.getByTestId("keys-view")).toBeVisible();
});

test("deep-linking: Back and Forward walk the visited views", async ({ page }) => {
  await signIn(page); // at "/"

  await page.getByTestId("tab-catalog").click();
  await expect(page.getByTestId("discovery-view")).toBeVisible();
  await page.getByTestId("tab-usage").click();
  await expect(page).toHaveURL(/\/usage$/);

  // Back → Catalog, Back → Overview: the browser button restores each prior view by URL.
  await page.goBack();
  await expect(page).toHaveURL(/\/catalog$/);
  await expect(page.getByTestId("discovery-view")).toBeVisible();

  await page.goBack();
  await expect(page).toHaveURL(/\/$/);
  await expect(page.getByTestId("meter-home")).toBeVisible();

  // Forward → Catalog again: history is symmetric.
  await page.goForward();
  await expect(page).toHaveURL(/\/catalog$/);
  await expect(page.getByTestId("discovery-view")).toBeVisible();
});

test("deep-linking: Catalog sub-views are their own URLs and are Back-walkable", async ({ page }) => {
  await signIn(page);

  await page.getByTestId("tab-catalog").click();
  await expect(page).toHaveURL(/\/catalog$/); // models is the default at bare /catalog
  await expect(page.getByTestId("catalog-view")).toBeVisible();

  await page.getByTestId("discovery-tab-providers").click();
  await expect(page).toHaveURL(/\/catalog\/providers$/);
  await expect(page.getByTestId("provider-directory")).toBeVisible();

  await page.getByTestId("discovery-tab-rankings").click();
  await expect(page).toHaveURL(/\/catalog\/rankings$/);
  await expect(page.getByTestId("rankings-view")).toBeVisible();

  // Back returns to the providers sub-view (not straight out of the Catalog).
  await page.goBack();
  await expect(page).toHaveURL(/\/catalog\/providers$/);
  await expect(page.getByTestId("provider-directory")).toBeVisible();

  // A hard load of a sub-view URL lands directly on it.
  await page.goto("/catalog/rankings");
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();
  await expect(page.getByTestId("rankings-view")).toBeVisible();
});
