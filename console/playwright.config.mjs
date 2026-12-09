import { defineConfig } from "@playwright/test";
export default defineConfig({
  testDir: "./tests",
  testMatch: "*.spec.mjs",
  workers: 1,
  timeout: 90_000,
  retries: 0,
  reporter: "list",
  use: {
    actionTimeout: 10_000,
    baseURL: process.env.NUCLEUS_TEST_ORIGIN,
    browserName: "chromium",
    trace: "off",
    screenshot: "off",
    video: "off",
  },
});
