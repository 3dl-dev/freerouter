import { expect, test } from "@playwright/test";

// ─────────────────────────────────────────────────────────────────────────────
// BECOME A PROVIDER (freerouter-6ff), automated end-to-end in a REAL browser.
//
// A fresh visitor holding NO key SELF-REGISTERS as a provider — open self-register, no
// operator approval — and immediately onboards a vendor that lists live for sale. This
// closes the two-sided-supply loop: there was previously no HTTP path that MINTS a
// provider (SignupProvider was reachable only via an e2e seed / direct runtime mint), so
// no stranger could actually become a seller. Nothing is mocked at the meter boundary:
// cmd/e2egateway wires the REAL provisioner (POST /api/v1/providers/signup mints a
// provider-flagged forge tenant through the linked meter) and the REAL onboarding service
// + go-live gate + durable descriptor store. Only the descriptor GENERATOR (deterministic
// fake) and the vendor UPSTREAM (a local mock) are stand-ins, exactly as the always-green
// onboardsvc test establishes.
//
//   1. BECOME A PROVIDER — a fresh visitor (no key) clicks "Become a provider"; the gateway
//      mints a fresh PROVIDER-flagged tenant + key and signs them in. The tenant badge shows
//      the provider-namespaced account and the Provider tab appears (is_provider=true →
//      RequireProvider will let it onboard).
//   2. ONBOARD — the freshly self-registered provider submits a vendor's API surface; the
//      gateway generates → gates (live probe + seam-metering proof) → persists it live, and
//      the vendor lists with its model — proving become-a-provider → onboard → listed, with
//      no operator and no code.
//
// Green here + green main ⇒ a stranger can actually become a seller. See docs/dev/e2e.md.
// ─────────────────────────────────────────────────────────────────────────────

// The vendor the freshly self-registered provider onboards. The harness's deterministic
// generator returns this "acme" vendor regardless of the submitted surface (as the
// always-green onboardsvc test does); descstore.Save + catalog.Register are idempotent, so
// this spec is order-independent of the pre-seeded-provider onboard spec.
const SELF_ONBOARD_SLUG = "acme";
const SELF_ONBOARD_MODEL = "acme/acme-fast-1";

test("become-a-provider: a fresh visitor self-registers as a provider, then onboards a vendor", async ({
  page,
}) => {
  // ── 1. BECOME A PROVIDER: a fresh visitor holding NO key self-registers. ──
  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");

  // No key pasted, no consumer account — straight to open self-register.
  await page.getByTestId("tab-become-provider").click();
  await page.getByTestId("become-provider-name").fill("Acme Inference");
  await page.getByTestId("become-provider-submit").click();

  // The minted provider key resolved through the linked meter and landed the visitor in a
  // provider-flagged tenant context: the account carries the provider namespace prefix, and
  // the shell reveals the Provider onboarding tab (is_provider=true).
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();
  await expect(page.getByTestId("tenant-badge")).toContainText("tenant provider-acme-inference");
  await expect(page.getByTestId("provider-badge")).toBeVisible();
  await expect(page.getByTestId("tab-provider")).toHaveCount(1);

  // ── 2. ONBOARD: the freshly self-registered provider lists a vendor entirely in-browser. ──
  await page.getByRole("button", { name: "Provider" }).click();
  await expect(page.getByTestId("provider-onboard")).toBeVisible();

  await page.getByTestId("onboard-docs-url").fill("https://acme.example/docs");
  await page.getByTestId("onboard-base-url").fill("https://acme.example/v1");
  await page.getByTestId("onboard-key-env").fill("ACME_KEY");
  await page.getByTestId("onboard-secret").fill("sk-acme-provider-secret");
  await page.getByTestId("onboard-submit").click();

  // The descriptor passed the go-live gate (live probe + seam-metering proof) and its model
  // is LISTED — the auth-gated onboarding endpoint (RequireProvider) accepted this tenant
  // because becoming a provider made it provider-flagged. No operator, no compile.
  const listed = page.getByTestId("onboard-listed");
  await expect(listed).toBeVisible({ timeout: 20_000 });
  await expect(page.getByTestId("onboard-slug")).toContainText(SELF_ONBOARD_SLUG);
  await expect(page.getByTestId("onboard-model")).toContainText(SELF_ONBOARD_MODEL);
  await expect(listed).toContainText("chat probed");
  await expect(listed).toContainText("stream probed");
});
