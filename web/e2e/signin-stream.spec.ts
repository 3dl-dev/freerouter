import { expect, test } from "@playwright/test";

// Browser e2e: Bearer sign-in -> tenant context -> authenticated tenant-context SSE
// stream, driven in a REAL headless browser against a REAL gateway wired to a SEEDED
// in-memory LINKED forge meter (cmd/e2egateway). Nothing is mocked at the auth or
// stream boundary: the key below is minted onto the dev-1 leaf of the seeded
// op-root -> team-a -> dev-1 tenant tree, and the gateway resolves it through the
// linked meter exactly as production will.
//
// This is the reusable AUTH+STREAM slice. The 0.1 e2e gate (freerouter-569) EXTENDS
// this same harness with the CHAT + ONBOARDING flow — see the "WHERE 569 PLUGS IN"
// notes at the bottom of this file.

// devKey is the seeded forge Bearer key on the dev-1 leaf (matches
// internal/core/auth_test.go and internal/metertest — one seeded credential across the
// Go and browser harnesses).
const DEV_KEY = "forge-sk-0123456789abcdef0123456789abcdef";

test("sign-in resolves the seeded tenant and streams tenant-context frames", async ({ page }) => {
  await page.goto("/");

  // The gateway is reachable: the health badge resolves to "ok" (real /health hit).
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");

  // Sign in with the seeded Bearer key. The gateway resolves it through the LINKED
  // meter to a real nested tenant — freerouter stores no key to do it (C-1).
  await expect(page.getByTestId("auth-placeholder")).toBeVisible();
  await page.getByTestId("key-input").fill(DEV_KEY);
  await page.getByRole("button", { name: "Continue" }).click();

  // Tenant context renders: the resolved node is dev-1, parent team-a — proving the
  // Bearer -> linked-meter Resolve -> TenantRef path end-to-end in the browser.
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();
  await expect(page.getByTestId("tenant-badge")).toContainText("tenant dev-1");
  const shell = page.getByTestId("authenticated-shell");
  await expect(shell.getByText("account dev-1")).toBeVisible();
  await expect(shell.getByText("parent team-a")).toBeVisible();

  // Open the authenticated SSE stream and assert tenant-context frames arrive, each
  // carrying the resolved tenant identity, and the stream terminates ("done").
  const panel = page.getByTestId("stream-panel");
  await panel.getByRole("button", { name: "Open stream" }).click();

  const log = page.getByTestId("stream-log");
  await expect(log).toBeVisible();
  await expect(log).toContainText("freerouter.session");
  await expect(log).toContainText("dev-1/team-a");

  // The seeded stream emits a bounded 3-frame sequence (#0..#2) then [DONE].
  await expect(log).toContainText("#0");
  await expect(log).toContainText("#2");
  await expect(panel).toContainText("status done");
});

test("an unknown key is rejected by the linked resolver, not a local table", async ({ page }) => {
  // Boundary proof (C-2): the gateway holds no key table; a key the seeded meter never
  // minted is rejected by the LINKED resolver and surfaces as a sign-in error — the
  // authenticated shell never renders.
  await page.goto("/");
  await page.getByTestId("key-input").fill("forge-sk-ffffffffffffffffffffffffffffffff");
  await page.getByRole("button", { name: "Continue" }).click();

  await expect(page.getByTestId("signin-error")).toBeVisible();
  await expect(page.getByTestId("authenticated-shell")).toHaveCount(0);
});

// ─────────────────────────────────────────────────────────────────────────────
// WHERE freerouter-569 (the 0.1 e2e GATE) PLUGS IN
//
// This file is the auth+stream slice. 569 EXTENDS this same harness — same seeded
// meter (cmd/e2egateway) and same real browser — with the product flow, at two seams:
//
//   1. CHAT step. After sign-in above, 569 navigates to the Chat surface
//      (page.getByRole("button", { name: "Chat" }).click() — rendered by the Web lane,
//      freerouter-1e4), submits a prompt, and asserts a metered chat.completion streams
//      back token-by-token. That reuses the SAME authenticated-SSE plumbing this test
//      opens via "Open stream" (internal/core/stream.go) — swap the tenant-context
//      frames for real chat.completion.chunk frames from the routing lane
//      (freerouter-ffa) egressing through forge. To seed a priced model + mock upstream
//      for that egress, boot cmd/e2egateway from internal/metertest's fixture wiring
//      (SetPrice + SetOperatorCredential + Upstream) instead of the bare tenant tree.
//
//   2. ONBOARDING step. Before the chat step, 569 drives the onboarding/keys flow
//      (also freerouter-1e4): landing -> obtain/enter a key -> the same sign-in this
//      test performs. The sign-in assertions here (tenant-badge, account/parent) are
//      the checkpoint 569 reuses to confirm onboarding lands the user in a resolved
//      tenant context before the chat step runs.
//
// The invariant 569 must hold to (inherited here): real browser + real gateway + real
// seeded linked meter; nothing mocked at the auth/stream boundary.
// ─────────────────────────────────────────────────────────────────────────────
