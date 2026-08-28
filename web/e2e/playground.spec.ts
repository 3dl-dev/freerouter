import { expect, test } from "@playwright/test";

// ─────────────────────────────────────────────────────────────────────────────
// THE MULTI-TURN PLAYGROUND (OpenRouter-parity epic #7), automated end-to-end in a
// REAL browser against REAL services — nothing mocked at the meter boundary (only the
// provider upstream is a local mock, exactly as production egresses to a real Groq).
//
// Beyond the single-shot chat the 0.1 dogfood exercised, this drives the playground as a
// real chatroom: a system prompt applied at the top of the conversation, a genuine
// multi-turn thread (user + assistant turns rendered together), the FULL history sent on
// every request (not just the latest message), and the OpenAI sampling params surfaced in
// the UI reaching the request.
//
// GROUND-SOURCE PROOF that the browser really sends the whole conversation + params: the
// pre-seeded groq mock upstream records the last /chat/completions body the router
// forwarded to it, exposed through a harness-only route (GET /e2e/vendor/last-chat). After
// the SECOND send we read it back and assert the request carried [system, user1,
// assistant1, user2] plus the temperature the UI set — i.e. the gateway relayed verbatim
// what the playground assembled client-side (the gateway holds no conversation).
//
// The playground tenant is a dedicated prepaid leaf on its OWN billing terminus
// (cmd/e2egateway seedPlaygroundTenant), so its metered conversation debits only its wallet
// and never perturbs the op-root balance the dogfood-chat spec asserts.
// ─────────────────────────────────────────────────────────────────────────────

// Seeded forge Bearer key on the dedicated playground leaf (matches cmd/e2egateway).
const PLAYGROUND_KEY = "forge-sk-55555555555555555555555555555555";

// The routable model id the ONBOARDED Groq adapter exposes — the same one dogfood drives.
const ONBOARDED_MODEL = "groq/llama-3.3-70b-versatile";

// The mock Groq upstream's deterministic reply (cmd/e2egateway/vendor.go).
const VENDOR_REPLY = "pong from the onboarded groq vendor";

const SYSTEM_PROMPT = "You are a terse test assistant.";
const FIRST_MSG = "first turn hello";
const SECOND_MSG = "second turn follow-up";
const TEMPERATURE = "0.2";

test("epic #7 playground: system prompt + multi-turn history + params reach the request", async ({ page }) => {
  // ── Sign in as the dedicated playground tenant (isolated billing terminus). ──
  await page.goto("/");
  await expect(page.getByTestId("gateway-health")).toContainText("gateway ok");
  await page.getByTestId("key-input").fill(PLAYGROUND_KEY);
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.getByTestId("authenticated-shell")).toBeVisible();
  await expect(page.getByTestId("tenant-badge")).toContainText("tenant playground-e2e");

  // ── Open the Chat playground; the model auto-selects the onboarded vendor model. ──
  await page.getByRole("button", { name: "Chat" }).click();
  await expect(page.getByTestId("chat-playground")).toBeVisible();
  await expect(page.getByTestId("chat-model")).toHaveValue(ONBOARDED_MODEL);

  // Empty state before any turn.
  await expect(page.getByTestId("chat-empty")).toBeVisible();

  // ── Set a system prompt and a temperature (advanced panel) BEFORE sending. ──
  await page.getByTestId("chat-system").fill(SYSTEM_PROMPT);
  await page.getByTestId("chat-advanced-toggle").click();
  await expect(page.getByTestId("chat-advanced")).toBeVisible();
  await page.getByTestId("chat-temperature").fill(TEMPERATURE);

  // ── FIRST turn: send a message; the reply streams into the newest assistant bubble. ──
  await page.getByTestId("chat-prompt").fill(FIRST_MSG);
  await page.getByTestId("chat-send").click();
  await expect(page.getByTestId("chat-reply")).toContainText(VENDOR_REPLY);
  await expect(page.getByTestId("chat-send")).toBeEnabled();

  // The thread renders the first user turn and the first assistant reply together.
  const thread = page.getByTestId("chat-thread");
  await expect(thread).toContainText(FIRST_MSG);
  await expect(thread).toContainText(VENDOR_REPLY);
  await expect(page.getByTestId("chat-msg-user")).toHaveCount(1);

  // ── SECOND turn: the whole conversation is sent, not just this message. ──
  await page.getByTestId("chat-prompt").fill(SECOND_MSG);
  await page.getByTestId("chat-send").click();
  await expect(page.getByTestId("chat-reply")).toContainText(VENDOR_REPLY);
  await expect(page.getByTestId("chat-send")).toBeEnabled();

  // Both turns now render in the thread (two user bubbles, two assistant replies).
  await expect(page.getByTestId("chat-msg-user")).toHaveCount(2);
  await expect(page.getByTestId("chat-msg-assistant")).toHaveCount(2);
  await expect(thread).toContainText(FIRST_MSG);
  await expect(thread).toContainText(SECOND_MSG);

  // ── GROUND-SOURCE: read the exact body the router forwarded to the upstream for the
  //    SECOND request. It must carry the full history [system, user1, assistant1, user2]
  //    and the temperature the UI set — proving the browser sent the whole conversation +
  //    params and the gateway relayed them verbatim. ──
  const resp = await page.request.get("/e2e/vendor/last-chat");
  expect(resp.ok()).toBeTruthy();
  const body = (await resp.json()) as {
    messages?: { role: string; content: string }[];
    temperature?: number;
  };

  const messages = body.messages ?? [];
  expect(messages.map((m) => m.role)).toEqual(["system", "user", "assistant", "user"]);
  expect(messages[0].content).toContain(SYSTEM_PROMPT);
  expect(messages[1].content).toContain(FIRST_MSG);
  expect(messages[2].content).toContain(VENDOR_REPLY);
  expect(messages[3].content).toContain(SECOND_MSG);
  // The sampling param the UI set reached the forwarded request.
  expect(body.temperature).toBe(Number(TEMPERATURE));

  // ── Reset clears the conversation (thread empties; no assistant reply remains). ──
  await page.getByTestId("chat-reset").click();
  await expect(page.getByTestId("chat-empty")).toBeVisible();
  await expect(page.getByTestId("chat-reply")).toHaveCount(0);
  await expect(page.getByTestId("chat-msg-user")).toHaveCount(0);
});
