import { defineConfig } from "@playwright/test";

// Started by internal/e2e TestWebPortal, which sets up the stack and passes
// it in CCDASH_* variables. The portal picks its language from the browser:
// ja-JP keeps the labels the specs click.
export default defineConfig({
  testDir: "./tests",
  timeout: 60_000,
  expect: { timeout: 20_000 },
  // Every spec starts its own sessions, so they run side by side.
  fullyParallel: true,
  workers: Number(process.env.PW_WORKERS || 4),
  retries: 0,
  use: {
    baseURL: process.env.CCDASH_HUB,
    locale: "ja-JP",
    timezoneId: "Asia/Tokyo",
    viewport: { width: 1400, height: 900 },
    trace: "retain-on-failure",
  },
});
