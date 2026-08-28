import { expect, test } from "@playwright/test";

// ─────────────────────────────────────────────────────────────────────────────
// THE 0.1 CUT-GATE DEMO (freerouter-569), automated end-to-end in a REAL browser.
//
// A single browser-driven test performs the full dogfood against REAL services —
// nothing mocked at the meter boundary (only the provider upstream is a local mock,
// standing in for the vendor, exactly as production egresses to a real Groq):
//
//   1. ONBOARDING / sign-in — land in a resolved forge tenant context (op-root →
//      team-a → dev-1) by signing in with the seeded key. The gateway resolves it
//      THROUGH the linked meter; freerouter stores no key.
//   2. CHAT through the SKILL-ONBOARDED adapter — the Chat playground's model picker
//      is populated FROM the gateway catalog (GET /models), which serves the model the
//      onboarded Groq adapter (.claude/skills/onboard-vendor → internal/adapter/groq)
//      discovered. Submitting a prompt streams a reply token-by-token, routed
//      groq adapter → mock upstream → metered un-bypassably through the forge seam.
//   3. LEDGER — the streamed completion is Reserved/Settled/recorded in the tenant's
//      forge sub-wallet at egress; no token leaves un-metered.
//   4. USAGE — the Usage view shows THIS request's metered cost (read back via GET
//      /generation) and the debited wallet balance (GET /credits). Every number comes
//      FROM the linked ledger; freerouter computes none of it.
//
// Green here + green main ⇒ 0.1 is cuttable (internal). The harness is cmd/e2egateway
// (real gateway + real linked forge meter + real catalog with the onboarded adapter)
// serving the built SPA from one origin — see docs/dev/e2e.md.
// ─────────────────────────────────────────────────────────────────────────────

// Seeded forge Bearer key on the dev-1 leaf (matches cmd/e2egateway / internal/metertest).
const DEV_KEY = "forge-sk-0123456789abcdef0123456789abcdef";

// The routable model id the ONBOARDED Groq adapter exposes via catalog discovery. It is the
// vendor slug + the vendor's model id — proving the chat really goes through that adapter.
const ONBOARDED_MODEL = "groq/llama-3.3-70b-versatile";

// The mock Groq upstream's deterministic reply (cmd/e2egateway/vendor.go), streamed one word
// per SSE event. Seeing this exact content in the browser proves the completion egressed
// through the onboarded adapter to the (mock) groq vendor.
const VENDOR_REPLY = "pong from the onboarded groq vendor";

test("0.1 gate: onboarded-adapter chat streams and meters into the forge ledger", async ({ page }) => {
  // ── 1. Gateway reachable + onboarding sign-in lands a resolved tenant context. ──
  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");

  await page.getByTestId("key-input").fill(DEV_KEY);
  await page.getByRole("button", { name: "Continue" }).click();

  await expect(page.getByTestId("authenticated-shell")).toBeVisible();
  await expect(page.getByTestId("tenant-badge")).toContainText("tenant dev-1");

  // ── 2. Chat surface: the model picker is populated FROM the gateway catalog, and the
  //       auto-selected model is the SKILL-ONBOARDED vendor's model (GET /models served the
  //       adapter's discovered catalog). This is assertion (3): prove the onboarded path. ──
  await page.getByRole("button", { name: "Chat" }).click();
  await expect(page.getByTestId("chat-playground")).toBeVisible();
  await expect(page.getByTestId("chat-model")).toHaveValue(ONBOARDED_MODEL);

  // ── Send a prompt; the reply streams back token-by-token through the onboarded adapter. ──
  await page.getByTestId("chat-prompt").fill("say hello");
  await page.getByTestId("chat-send").click();

  // The reply renders and assembles the mock vendor's exact multi-word content — proving the
  // completion routed groq-adapter → mock upstream (not the wire-shape stub, which never runs
  // when a catalog is wired). The streaming plumbing (fetch body-reader SSE) is the same one
  // the 830 slice exercises frame-by-frame.
  const reply = page.getByTestId("chat-reply");
  await expect(reply).toBeVisible();
  await expect(reply).toContainText(VENDOR_REPLY);

  // ── 4. Usage: THIS request's metered cost + the debited balance, both FROM the ledger. ──
  // The final usage chunk + GET /generation + GET /credits populate the Chat playground's
  // usage panel. Cost is the seam-settled figure (11 prompt × $0.59/MTok + 7 completion ×
  // $0.79/MTok = $0.00001202 → displayed $0.000012). freerouter computes none of it.
  await expect(page.getByTestId("usage-cost")).toContainText("$0.000012");
  await expect(page.getByTestId("usage-tokens")).toContainText("11 + 7");
  // The generation id badge reads back the completion via the ledger lookup key.
  await expect(page.getByTestId("usage-generation")).toContainText("gen-");
  // The nested sub-wallet was debited by exactly the settled cost ($5.000000 → $4.999988).
  await expect(page.getByTestId("usage-balance")).toContainText("$4.999988");

  // ── The Usage tab reads the same numbers straight from the linked ledger (GET /credits +
  //    GET /generation), independent of the chat panel's cached read. ──
  await page.getByRole("button", { name: "Usage" }).click();
  await expect(page.getByTestId("wallet-balance")).toContainText("$4.999988");
  const usagePanel = page.getByTestId("usage-panel");
  await expect(usagePanel.getByTestId("usage-cost")).toContainText("$0.000012");
  await expect(usagePanel.getByTestId("usage-tokens")).toContainText("11 + 7");
});
