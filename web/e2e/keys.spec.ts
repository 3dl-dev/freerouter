import { expect, test } from "@playwright/test";

// Browser e2e: the API-KEY management + SETTINGS surfaces (OpenRouter-parity epic #8), driven in a
// REAL headless browser against the REAL gateway wired to the seeded linked meter (cmd/e2egateway).
// A signed-in tenant creates a NAMED key (its secret shown ONCE), sees it listed by name (never the
// secret, C-19), disables and deletes it, and saves an account setting. Nothing is mocked at the
// meter boundary: /api/v1/keys mints/lists/revokes through the metering library via the provisioner
// seam, and /api/v1/settings persists product preferences in the gateway's product store.

// devKey is the seeded forge Bearer key on the dev-1 leaf (matches the Go harness). Every tenant
// gets the Keys + Settings tabs.
const DEV_KEY = "fr-sk-0123456789abcdef0123456789abcdef";

// A unique key name per run keeps the flow independent of any residue in the process-local store.
const KEY_NAME = `ci-bot-e2e-${Date.now()}`;

async function signIn(page: import("@playwright/test").Page): Promise<void> {
  await page.getByTestId("key-input").fill(DEV_KEY);
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();
}

test("Keys: create a named key (shown once), list it, disable and delete it", async ({ page }) => {
  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");
  await signIn(page);

  // Open the Keys tab — the key-management table lives alongside BYOK.
  await page.getByTestId("tab-keys").click();
  await expect(page.getByTestId("apikeys-view")).toBeVisible();

  // Create a named key with a per-key limit.
  await page.getByTestId("apikey-name").fill(KEY_NAME);
  await page.getByTestId("apikey-limit").fill("25");
  await page.getByTestId("apikey-create").click();

  // The raw secret is shown EXACTLY ONCE in the copy-once banner.
  const banner = page.getByTestId("apikey-fresh");
  await expect(banner).toBeVisible();
  const secret = (await page.getByTestId("apikey-fresh-secret").textContent())?.trim() ?? "";
  expect(secret.startsWith("fr-sk-")).toBeTruthy();

  // The key is now listed by NAME in the table (read back through GET /api/v1/keys).
  const table = page.getByTestId("apikeys-table");
  await expect(table).toBeVisible();
  const row = page.getByRole("row").filter({ hasText: KEY_NAME });
  await expect(row).toBeVisible();
  // The listing shows a masked, non-secret label — NEVER the raw secret (C-19).
  await expect(row).not.toContainText(secret);

  // Dismiss the one-time banner; the secret is now gone from the page entirely (C-19).
  await page.getByTestId("apikey-fresh-dismiss").click();
  await expect(banner).toBeHidden();
  await expect(page.locator("body")).not.toContainText(secret);

  // Disable the key → its status flips to "disabled".
  await row.getByRole("button", { name: "Disable" }).click();
  await expect(page.getByRole("row").filter({ hasText: KEY_NAME })).toContainText("disabled");

  // Delete the key → it disappears from the listing.
  await page.getByRole("row").filter({ hasText: KEY_NAME }).getByRole("button", { name: "Delete" }).click();
  await expect(page.getByRole("row").filter({ hasText: KEY_NAME })).toHaveCount(0);
});

test("Settings: save a default data-policy and see it persist", async ({ page }) => {
  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");
  await signIn(page);

  await page.getByTestId("tab-settings").click();
  await expect(page.getByTestId("settings-view")).toBeVisible();

  // Save a privacy default (deny prompt-training) plus a default provider prefs object.
  await page.getByTestId("settings-data-collection").selectOption("deny");
  await page.getByTestId("settings-provider").fill('{"sort":"price"}');
  await page.getByTestId("settings-save").click();
  await expect(page.getByTestId("settings-notice")).toBeVisible();

  // Reload, reopen Settings — the saved default is read back (server-side state). The durable
  // sign-in survives the reload: the persisted key auto-restores the session, no re-sign-in.
  await page.reload();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();
  await page.getByTestId("tab-settings").click();
  await expect(page.getByTestId("settings-data-collection")).toHaveValue("deny");
  await expect(page.getByTestId("settings-provider")).toContainText("price");
});
