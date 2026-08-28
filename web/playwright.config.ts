import { defineConfig, devices } from "@playwright/test";

// Browser e2e harness for the freerouter web shell (freerouter-830).
//
// It drives a REAL headless browser through Bearer sign-in -> tenant context ->
// authenticated tenant-context SSE stream, against a REAL gateway wired to a SEEDED
// in-memory LINKED forge meter (cmd/e2egateway boots meterlib.NewInMemoryDev with the
// same op-root -> team-a -> dev-1 tree the Go auth test seeds). Nothing is mocked at
// the auth/stream boundary.
//
// The `webServer` below builds+runs that single-origin gateway (API + built SPA on one
// listener). The SPA itself is built by the `test:e2e` npm script (`vite build`) before
// Playwright starts, so this server only needs the dist/ bundle to exist.
//
// This is the reusable harness the 0.1 e2e gate (freerouter-569) EXTENDS with the
// chat + onboarding flow — see e2e/signin-stream.spec.ts for exactly where 569 plugs in.

const PORT = Number(process.env.FR_E2E_PORT ?? 8791);
const BASE_URL = `http://127.0.0.1:${PORT}`;

export default defineConfig({
  testDir: "./e2e",
  fullyParallel: false,
  forbidOnly: !!process.env.CI,
  retries: 0,
  workers: 1,
  reporter: [["list"]],
  timeout: 30_000,
  expect: { timeout: 10_000 },
  use: {
    baseURL: BASE_URL,
    trace: "on-first-retry",
  },
  projects: [
    { name: "chromium", use: { ...devices["Desktop Chrome"] } },
  ],
  webServer: {
    // Boot the seeded, meter-wired gateway that also serves the built SPA (web/dist)
    // from a single origin. `go run` compiles from the module, so no prebuilt binary
    // is required. Fails fast if `dist/` is missing (run `vite build` first — the
    // test:e2e script does).
    command: `go run github.com/3dl-dev/freerouter/cmd/e2egateway -addr 127.0.0.1:${PORT} -dist dist`,
    url: `${BASE_URL}/health`,
    reuseExistingServer: !process.env.CI,
    timeout: 120_000,
    stdout: "pipe",
    stderr: "pipe",
  },
});
