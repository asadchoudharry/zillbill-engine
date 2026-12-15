import { defineConfig } from '@playwright/test';

export default defineConfig({
  testDir: './',
  testMatch: 'session-cookie.spec.mjs',
  timeout: 45_000,
  fullyParallel: false,
  retries: 0,
  reporter: 'list',
  use: {
    browserName: 'chromium',
    ignoreHTTPSErrors: true,
    trace: 'retain-on-failure'
  }
});
