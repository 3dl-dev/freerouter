import { expect, test } from "@playwright/test";

// Browser e2e for the config-driven BRANDING surface (freerouter-ad9), driven in a REAL
// headless browser against the REAL gateway (cmd/e2egateway serves the DEFAULT branding —
// no FREEROUTER_BRAND_* env is set on the harness). Two proofs:
//
//   1. DEFAULT: with branding unset, the app is identical to today — the header and the
//      document title both read the generic "freerouter", and no operator accent is applied.
//   2. CUSTOM: with the public GET /api/v1/branding response stubbed to an operator's config,
//      the SPA APPLIES it — the header name, the document title, and the --fr-accent theme
//      variable all reflect the operator's skin, with NO code change. This exercises the SPA's
//      apply path against the real bundle; the Go tests cover the gateway serving real env.

test("default branding: the app shows the generic 'freerouter' name and no operator accent", async ({
  page,
}) => {
  await page.goto("/");

  // The gateway is reachable (real /health) — the same checkpoint the other specs use.
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");

  // The header brand and the document title are the generic default.
  await expect(page.getByTestId("fr-brand")).toHaveText("freerouter");
  await expect(page).toHaveTitle("freerouter");

  // No logo and no operator links render when unset (the default UI is unchanged).
  await expect(page.getByTestId("fr-brand-logo")).toHaveCount(0);
  await expect(page.getByTestId("fr-brand-docs")).toHaveCount(0);
  await expect(page.getByTestId("fr-brand-support")).toHaveCount(0);
});

test("custom branding: the SPA applies the operator's name, accent, and links from config", async ({
  page,
}) => {
  // Stub the PUBLIC branding endpoint with an operator's overlay config BEFORE navigation, so
  // the app reads it on load exactly as it would from a FREEROUTER_BRAND_*-configured gateway.
  await page.route("**/api/v1/branding", (route) =>
    route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        name: "Acme Inference",
        accent: "#ff5722",
        support_url: "https://support.example.com",
        docs_url: "https://docs.example.com",
      }),
    }),
  );

  await page.goto("/");

  // The header name and the document title reflect the operator's brand.
  await expect(page.getByTestId("fr-brand")).toHaveText("Acme Inference");
  await expect(page).toHaveTitle("Acme Inference");

  // The operator accent is applied to the --fr-accent theme variable on the document root.
  const accent = await page.evaluate(() =>
    getComputedStyle(document.documentElement).getPropertyValue("--fr-accent").trim(),
  );
  expect(accent).toBe("#ff5722");

  // The docs + support links render and point at the operator's URLs.
  await expect(page.getByTestId("fr-brand-docs")).toHaveAttribute(
    "href",
    "https://docs.example.com",
  );
  await expect(page.getByTestId("fr-brand-support")).toHaveAttribute(
    "href",
    "https://support.example.com",
  );
});
