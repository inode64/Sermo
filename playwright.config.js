const { defineConfig, devices } = require("@playwright/test");

module.exports = defineConfig({
  testDir: "./tests/web",
  outputDir: "./test-results/playwright",
  fullyParallel: true,
  // A few tests assert on timer/microtask windows (the double-click monitor
  // guard, inline-expansion fills). On CI's shared 2-core runners any parallel
  // worker contention starves the CPU and stretches those windows past their
  // timeouts, so even retries fail. Run serially on CI — each test then gets a
  // full core and the windows hold — and keep retries as headroom; local dev
  // keeps Playwright's default, half of the logical cores.
  workers: process.env.CI ? 1 : undefined,
  forbidOnly: !!process.env.CI,
  retries: process.env.CI ? 2 : 0,
  reporter: "dot",
  use: {
    baseURL: process.env.WEB_FIXTURE_URL,
    screenshot: "only-on-failure",
    // Recording every test to keep the few that fail costs a third of the run.
    // To trace a failure seen without retries, run that test with --trace=on.
    trace: "on-first-retry",
  },
  projects: [
    { name: "desktop", use: { ...devices["Desktop Chrome"] } },
    { name: "mobile", use: { ...devices["Pixel 7"] } },
  ],
  webServer: {
    command: "node tests/web/server.mjs",
    // The fixture takes a free port, so two checkouts can test at the same
    // time. Playwright exports the named group as WEB_FIXTURE_URL.
    wait: { stdout: /listening on (?<web_fixture_url>http:\S+)/ },
    timeout: 10000,
  },
});
