import { expect, test, type Page } from "@playwright/test";

// ─────────────────────────────────────────────────────────────────────────────
// DISCOVERY UX (OpenRouter-parity epic #6), driven end-to-end in a REAL browser.
//
// This exercises the four discovery surfaces the lane adds, all reading the REAL gateway
// read endpoints (GET /models, /models/:a/:s/endpoints, /providers) against the seeded
// meter-wired harness — nothing mocked at the read boundary:
//
//   1. Rich catalog FILTERS — the provider facet narrows the model grid.
//   2. Per-model PROVIDER-COMPARISON table — the seeded model is served by TWO providers
//      (groq + the harness's second "Alt Vendor" endpoint, epic #2 breadth), each shown with
//      price AND the MEASURED telemetry (uptime / latency / throughput, epic #3).
//   3. Provider DIRECTORY — the distinct providers, from GET /providers.
//   4. RANKINGS — an honestly-labeled leaderboard over the provider endpoints.
//
// The harness (cmd/e2egateway) seeds the multi-provider catalog + endpoint telemetry the
// comparison table asserts against — see seedCatalog / comparisonProvider there.
// ─────────────────────────────────────────────────────────────────────────────

// The seeded dev-1 leaf key (cmd/e2egateway/main.go) — any signed-in tenant reaches the shell.
// Discovery is pure READs (catalog / endpoints / providers): it runs no chat and meters nothing,
// so it never perturbs a wallet another spec asserts a balance against.
const DEV_KEY = "fr-sk-0123456789abcdef0123456789abcdef";

// The seeded model both providers serve (groq first-registered = canonical; the alt vendor
// co-serves it purely to give the comparison table a second row).
const SHARED_MODEL = "groq/llama-3.3-70b-versatile";
// The second provider's OWN model — used to prove the provider facet narrows the grid.
const ALT_MODEL = "altvendor/mini-8b";

async function signIn(page: Page): Promise<void> {
  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");
  await page.getByTestId("key-input").fill(DEV_KEY);
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();
  await page.getByRole("button", { name: "Catalog" }).click();
  await expect(page.getByTestId("discovery-view")).toBeVisible();
}

test("discovery: the provider facet filter narrows the catalog", async ({ page }) => {
  await signIn(page);
  await expect(page.getByTestId("catalog-view")).toBeVisible();

  const sharedCard = page.locator(`[data-testid="catalog-card"][data-model="${SHARED_MODEL}"]`);
  const altCard = page.locator(`[data-testid="catalog-card"][data-model="${ALT_MODEL}"]`);
  await expect(sharedCard).toBeVisible();
  await expect(altCard).toBeVisible();

  // Apply the provider facet → only the alt vendor's OWN model (id namespace "altvendor")
  // remains; the groq-namespaced model drops out. The list demonstrably narrows.
  await page.getByTestId("catalog-filter-provider").selectOption("altvendor");
  await expect(altCard).toBeVisible();
  await expect(sharedCard).toHaveCount(0);
  await expect(page.getByTestId("catalog-count")).toContainText("1 model");

  // Reset restores the full grid.
  await page.getByTestId("catalog-filter-reset").click();
  await expect(sharedCard).toBeVisible();
  await expect(altCard).toBeVisible();
});

test("discovery: the per-model provider-comparison table shows >1 provider with price + telemetry", async ({
  page,
}) => {
  await signIn(page);

  // Open the multi-provider model's detail (which now carries the provider-comparison table).
  const sharedCard = page.locator(`[data-testid="catalog-card"][data-model="${SHARED_MODEL}"]`);
  await expect(sharedCard).toBeVisible();
  await sharedCard.click();
  await expect(page.getByTestId("catalog-detail")).toHaveAttribute("data-model", SHARED_MODEL);

  // The comparison table lists BOTH providers serving the model.
  await expect(page.getByTestId("model-endpoints-table")).toBeVisible();
  await expect(page.getByTestId("model-endpoint-row")).toHaveCount(2);

  // The telemetry columns (epic #3) are present as headers…
  await expect(page.getByTestId("col-uptime")).toBeVisible();
  await expect(page.getByTestId("col-latency")).toBeVisible();
  await expect(page.getByTestId("col-throughput")).toBeVisible();

  // …and each provider row carries price + REAL measured telemetry (not "—").
  const groqRow = page.locator('[data-testid="model-endpoint-row"][data-provider="Groq"]');
  const altRow = page.locator('[data-testid="model-endpoint-row"][data-provider="Alt Vendor"]');
  await expect(groqRow).toBeVisible();
  await expect(altRow).toBeVisible();

  await expect(groqRow.getByTestId("endpoint-price-in")).toContainText("/M");
  await expect(groqRow.getByTestId("endpoint-uptime")).toContainText("%");
  await expect(groqRow.getByTestId("endpoint-latency")).toContainText("ms");
  await expect(groqRow.getByTestId("endpoint-throughput")).toContainText("tok/s");
  await expect(altRow.getByTestId("endpoint-latency")).toContainText("ms");
  await expect(altRow.getByTestId("endpoint-throughput")).toContainText("tok/s");
});

test("discovery: the provider directory lists the distinct providers with correct model counts", async ({
  page,
}) => {
  await signIn(page);
  await page.getByTestId("discovery-tab-providers").click();
  await expect(page.getByTestId("provider-directory")).toBeVisible();

  await expect(page.getByTestId("provider-row").first()).toBeVisible();
  const groqRow = page.locator('[data-testid="provider-row"][data-slug="groq"]');
  const altRow = page.locator('[data-testid="provider-row"][data-slug="altvendor"]');
  await expect(groqRow).toBeVisible();
  await expect(altRow).toBeVisible();

  // The model count is SERVER-computed from the endpoint index, not an author-prefix join
  // (freerouter-e36). groq serves the one seeded model; altvendor CO-SERVES that same model id
  // AND its own mini-8b — so it must read "2 models". The old author-prefix logic undercounted it
  // to 1 because "groq/llama-3.3-70b-versatile" has author "groq", never "altvendor".
  await expect(groqRow.getByTestId("provider-modelcount")).toContainText("1 model");
  await expect(altRow.getByTestId("provider-modelcount")).toContainText("2 models");
});

test("discovery: the rankings view ranks endpoints by a labeled metric", async ({ page }) => {
  await signIn(page);
  await page.getByTestId("discovery-tab-rankings").click();
  await expect(page.getByTestId("rankings-view")).toBeVisible();
  await expect(page.getByTestId("rankings-table")).toBeVisible();
  await expect(page.getByTestId("rankings-row").first()).toBeVisible();

  // Switch to the MEASURED throughput metric and confirm the column + values reflect it.
  await page.getByTestId("rankings-metric").selectOption("throughput");
  await expect(page.getByTestId("rankings-metric-col")).toContainText("Throughput");
  await expect(page.getByTestId("rankings-metric-value").first()).toContainText("tok/s");
});
