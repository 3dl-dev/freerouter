import { expect, test } from "@playwright/test";

// ─────────────────────────────────────────────────────────────────────────────
// THE 0.3 GATE DEMO (freerouter-df8), automated end-to-end in a REAL browser.
//
// A provider self-onboards a NEW vendor entirely in the browser — no operator, no code,
// no redeploy — and a consumer then chats through that freshly self-listed vendor, the
// tokens landing in the linked ledger. Nothing is mocked at the meter boundary: the
// harness (cmd/e2egateway) wires the REAL onboarding service, the REAL go-live gate
// (structural validate → live probe over real HTTP → a REAL seam-metering proof on the
// linked SQLite ledger), and a REAL durable descriptor store. Only two things are
// stand-ins, exactly as the always-green Go onboardsvc test establishes:
//
//   • the descriptor GENERATOR — a deterministic fake (so the flow needs NO Claude key;
//     the real-Claude path is the operator-gated freerouter-f28), and
//   • the vendor UPSTREAM — a second local mock the generated descriptor points at.
//
//   1. PROVIDER SIGN-IN — sign in as a provider-flagged forge tenant (the supply side).
//   2. ONBOARD — submit the vendor's API surface; the gateway generates a descriptor,
//      GATES it (live probe + seam-metering proof), and PERSISTS it live. The UI shows the
//      vendor listed with its model — proving "generated → gated → listed" with no operator.
//   3. CONSUMER CHAT — a fresh, self-provisioned, funded consumer selects the freshly
//      self-listed model and chats; the reply streams from the self-onboard upstream and
//      the settled cost debits the consumer's OWN sub-wallet in the linked ledger.
//
// Green here + green main ⇒ the 0.3 gate is cuttable. See docs/dev/e2e.md.
// ─────────────────────────────────────────────────────────────────────────────

// The provider-flagged seeded key (cmd/e2egateway/onboard.go). Signing in with it lands the
// provider-namespaced tenant that reaches the in-app onboarding form.
const PROVIDER_KEY = "fr-sk-11111111111111111111111111111111";

// The vendor the provider self-onboards (distinct from the pre-seeded groq vendor, so a chat
// through it proves the RUNTIME onboard, not the boot-time catalog).
const SELF_ONBOARD_SLUG = "acme";
const SELF_ONBOARD_MODEL = "acme/acme-fast-1";
const SELF_ONBOARD_REPLY = "pong from the self-onboarded acme vendor";

test("0.3 gate: a provider self-onboards a vendor in-browser, then a consumer chats through it", async ({
  page,
}) => {
  // ── 1. PROVIDER SIGN-IN: land as a provider-flagged forge tenant. ──
  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");

  await page.getByTestId("key-input").fill(PROVIDER_KEY);
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();
  await expect(page.getByTestId("tenant-badge")).toContainText("tenant provider-acme-e2e");

  // ── 2. ONBOARD: submit the vendor's API surface entirely in the browser. The gateway
  //       runs the REAL onboarding flow (generate → gate → persist); nothing operator/code. ──
  await page.getByRole("button", { name: "Provider" }).click();
  await expect(page.getByTestId("provider-onboard")).toBeVisible();

  await page.getByTestId("onboard-docs-url").fill("https://acme.example/docs");
  await page.getByTestId("onboard-base-url").fill("https://acme.example/v1");
  await page.getByTestId("onboard-key-env").fill("ACME_KEY");
  await page.getByTestId("onboard-secret").fill("sk-acme-provider-secret");
  await page.getByTestId("onboard-submit").click();

  // The descriptor passed the go-live gate and its model is LISTED — the supply-side moat
  // delta: a vendor is live for sale with no operator in the loop and no compile.
  const listed = page.getByTestId("onboard-listed");
  await expect(listed).toBeVisible({ timeout: 20_000 });
  await expect(page.getByTestId("onboard-slug")).toContainText(SELF_ONBOARD_SLUG);
  await expect(page.getByTestId("onboard-model")).toContainText(SELF_ONBOARD_MODEL);
  await expect(listed).toContainText("chat probed");
  await expect(listed).toContainText("stream probed");

  // ── 3. CONSUMER CHAT: a fresh consumer self-provisions its OWN funded wallet and chats
  //       through the freshly self-listed vendor (a separate wallet from op-root, so this
  //       spec is order-independent of the other specs). ──
  await page.getByRole("button", { name: "Sign out" }).click();
  await page.getByTestId("tab-signup").click();
  await page.getByTestId("signup-name").fill("Acme Buyer");
  await page.getByTestId("signup-submit").click();
  // Capture the one-time key on the reveal step, then continue into the shell.
  await page.getByTestId("signup-continue").click();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();

  // The Provider (catalog-mutating onboarding) surface is GATED to providers (freerouter-b71):
  // this fresh consumer is NOT a provider, so its shell hides the Provider tab entirely. The
  // server-side RequireProvider gate is the authority; this asserts the UI mirrors it.
  await expect(page.getByTestId("tab-provider")).toHaveCount(0);

  // Fund the fresh sub-wallet with $5 of TEST funds through the linked ledger.
  await page.getByRole("button", { name: "Usage" }).click();
  await expect(page.getByTestId("wallet-balance")).toContainText("$0.000000");
  await page.getByTestId("topup-amount").fill("5");
  await page.getByTestId("topup-submit").click();
  await expect(page.getByTestId("wallet-balance")).toContainText("$5.000000");

  // Chat through the freshly self-listed model. It is routable in-process because the gated
  // descriptor was loaded into the live catalog (what a cold restart would do). The picker
  // defaults to the pre-seeded model, so select the self-onboarded one explicitly.
  await page.getByRole("button", { name: "Chat" }).click();
  await expect(page.getByTestId("chat-playground")).toBeVisible();
  // Wait for the picker to auto-populate (GET /models) so its effect has settled, then
  // OVERWRITE it with the self-onboarded model. Clear first (the field auto-fills the
  // pre-seeded model), then assert the exact value so a mis-typed id can't silently 404.
  const modelInput = page.getByTestId("chat-model");
  await expect(modelInput).not.toHaveValue("");
  await modelInput.fill("");
  await modelInput.fill(SELF_ONBOARD_MODEL);
  await expect(modelInput).toHaveValue(SELF_ONBOARD_MODEL);
  await page.getByTestId("chat-prompt").fill("say hello");
  await page.getByTestId("chat-send").click();

  // The reply streams the SELF-ONBOARD upstream's exact content — proving egress routed
  // through the runtime-onboarded vendor (not groq, not the wire-shape stub).
  const reply = page.getByTestId("chat-reply");
  await expect(reply).toBeVisible();
  await expect(reply).toContainText(SELF_ONBOARD_REPLY);

  // The settled cost lands in the linked ledger: 10 prompt × $1/MTok + 5 completion ×
  // $2/MTok = $0.000020, debiting the consumer's OWN sub-wallet ($5.000000 → $4.999980).
  // Every number comes FROM forge; freerouter computes none of it.
  await expect(page.getByTestId("usage-cost")).toContainText("$0.000020");
  await expect(page.getByTestId("usage-tokens")).toContainText("10 + 5");
  await expect(page.getByTestId("usage-balance")).toContainText("$4.999980");

  // The Usage tab reads the drawn-down balance straight from GET /credits.
  await page.getByRole("button", { name: "Usage" }).click();
  await expect(page.getByTestId("wallet-balance")).toContainText("$4.999980");
});
