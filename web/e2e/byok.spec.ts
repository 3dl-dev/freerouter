import { expect, test } from "@playwright/test";

// Browser e2e: the BYOK / Integrations surface (OpenRouter-parity epic #9), driven in a REAL
// headless browser against the REAL gateway wired to the seeded linked meter (cmd/e2egateway).
// A signed-in tenant adds its OWN provider key through the Keys tab and sees the vendor listed
// by NAME — the secret is NEVER shown back (C-19). Nothing is mocked at the meter/credential
// boundary: POST /api/v1/byok delegates to the metering library's credential resolver, and GET
// /api/v1/byok reads the configured vendor names back through the same seam.

// devKey is the seeded forge Bearer key on the dev-1 leaf (matches the Go harness). It is a
// plain consumer tenant — the Keys tab is available to every tenant, not just providers.
const DEV_KEY = "fr-sk-0123456789abcdef0123456789abcdef";

// The vendor the seeded catalog onboarded (cmd/e2egateway registers the groq adapter). The
// Keys dropdown derives its options from the live catalog, so "groq" is selectable.
const VENDOR = "groq";
// A fake provider secret the tenant brings. It must NEVER appear on any read-back surface.
const BYO_SECRET = "sk-my-own-groq-key-e2e-secret-000";

test("BYOK: a tenant adds a provider key and sees the vendor listed, never the secret", async ({ page }) => {
  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");

  // Sign in with the seeded key.
  await page.getByTestId("key-input").fill(DEV_KEY);
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();

  // Open the Keys / Integrations tab.
  await page.getByTestId("tab-keys").click();
  await expect(page.getByTestId("keys-view")).toBeVisible();
  // No provider keys configured yet.
  await expect(page.getByTestId("byok-empty")).toBeVisible();

  // Add a BYO key for the catalog vendor.
  await page.getByTestId("byok-vendor").selectOption(VENDOR);
  await page.getByTestId("byok-key").fill(BYO_SECRET);
  await page.getByTestId("byok-submit").click();

  // The vendor is now listed by NAME (read back through GET /api/v1/byok).
  await expect(page.getByTestId(`byok-vendor-${VENDOR}`)).toBeVisible();
  await expect(page.getByTestId(`byok-vendor-${VENDOR}`)).toContainText(VENDOR);

  // C-19: the secret is NEVER shown anywhere on the page after it was submitted.
  await expect(page.locator("body")).not.toContainText(BYO_SECRET);
  // The key input was cleared (the client retains no secret after sending it).
  await expect(page.getByTestId("byok-key")).toHaveValue("");

  // Reloading and returning to the tab still lists the vendor (server-side state via the seam),
  // and still never the secret. The durable sign-in survives the reload: the persisted key
  // auto-restores the session, so the shell comes back without re-pasting the key.
  await page.reload();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();
  await page.getByTestId("tab-keys").click();
  await expect(page.getByTestId(`byok-vendor-${VENDOR}`)).toBeVisible();
  await expect(page.locator("body")).not.toContainText(BYO_SECRET);
});
