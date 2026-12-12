import { defineConfig, devices } from "@playwright/test";

export default defineConfig({
  testDir: "./e2e",
  fullyParallel: true,
  forbidOnly: !!process.env.CI,
  retries: process.env.CI ? 1 : 0,
  workers: process.env.CI ? 2 : undefined,
  reporter: process.env.CI ? [["github"], ["html", { open: "never" }]] : "html",
  timeout: 30_000,

  use: {
    baseURL: "http://localhost:3000",
    trace: "on-first-retry",
    screenshot: "only-on-failure",
  },

  projects: [
    {
      name: "chromium",
      use: { ...devices["Desktop Chrome"] },
    },
  ],

  /**
   * Start Next.js in hermetic E2E test mode without a running Go backend.
   * Server-side middleware falls back to test cookies only when CANDELA_E2E_TEST=true
   * and BACKEND_URL is unreachable.
   */
  webServer: {
    command: "NODE_ENV=test pnpm run dev",
    url: "http://localhost:3000",
    reuseExistingServer: !process.env.CI,
    timeout: 30_000,
    env: {
      CANDELA_E2E_TEST: "true",
      NEXT_PUBLIC_DISABLE_ONBOARDING: "true",
    },
  },
});
