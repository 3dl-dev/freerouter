import { expect, test } from "@playwright/test";

// Browser e2e: the PRESETS surface (OpenRouter-parity #298), driven in a REAL headless browser
// against the REAL gateway wired to the seeded linked meter + memory product store
// (cmd/e2egateway). A signed-in tenant creates a preset in Settings (name + model + system prompt
// + a sampling param), sees it listed, then APPLIES it in the Chat playground and watches the
// preset's config load into the compose form. Nothing is mocked at the meter/store boundary:
// /api/v1/presets persists through the ProductStore and is read back on the next load.

// devKey is the seeded forge Bearer key on the dev-1 leaf (matches the Go harness).
const DEV_KEY = "fr-sk-0123456789abcdef0123456789abcdef";

// A unique preset name per run keeps the flow independent of any residue in the process store.
const PRESET_NAME = `e2e terse ${Date.now()}`;
const PRESET_MODEL = "openai/gpt-4o-mini";
const PRESET_SYSTEM = "You are extremely terse.";
const PRESET_TEMP = "0.2";

async function signIn(page: import("@playwright/test").Page): Promise<void> {
  await page.getByTestId("key-input").fill(DEV_KEY);
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();
}

test("Presets: create one in Settings, apply it in the playground, see the config load", async ({ page }) => {
  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");
  await signIn(page);

  // ── Create a preset in Settings. ──
  await page.getByTestId("tab-settings").click();
  await expect(page.getByTestId("presets-view")).toBeVisible();

  await page.getByTestId("preset-name").fill(PRESET_NAME);
  await page.getByTestId("preset-model").fill(PRESET_MODEL);
  await page.getByTestId("preset-system").fill(PRESET_SYSTEM);
  await page.getByTestId("preset-temperature").fill(PRESET_TEMP);
  await page.getByTestId("preset-save").click();

  // The create notice appears and the preset is listed (read back through GET /api/v1/presets).
  await expect(page.getByTestId("presets-notice")).toBeVisible();
  const row = page.getByRole("row").filter({ hasText: PRESET_NAME });
  await expect(row).toBeVisible();
  await expect(row).toContainText(PRESET_MODEL);

  // ── Apply the preset in the Chat playground. ──
  await page.getByTestId("tab-chat").click();
  await expect(page.getByTestId("chat-playground")).toBeVisible();

  // Select the preset by its name — the selector loads its config into the compose form.
  await page.getByTestId("chat-preset").selectOption({ label: PRESET_NAME });

  // The model, system prompt, and temperature loaded from the preset.
  await expect(page.getByTestId("chat-model")).toHaveValue(PRESET_MODEL);
  await expect(page.getByTestId("chat-system")).toHaveValue(PRESET_SYSTEM);
  // A sampling param auto-reveals the advanced controls; temperature is populated.
  await expect(page.getByTestId("chat-temperature")).toHaveValue(PRESET_TEMP);

  // ── The preset persists across a reload (server-side state, not a memory-only form). ──
  // The durable sign-in also survives the reload: the persisted key auto-restores the
  // session, so the shell comes back without re-pasting the key.
  await page.reload();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();
  await page.getByTestId("tab-settings").click();
  await expect(page.getByRole("row").filter({ hasText: PRESET_NAME })).toBeVisible();
});
