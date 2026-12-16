import { defineConfig } from '@playwright/test';

export default defineConfig({
  testDir: './',
  testMatch: '**/*.spec.mjs',
  timeout: 45_000,
  fullyParallel: false,
  retries: 0,
  reporter: [['list'], ['html', { outputFolder: 'playwright-report', open: 'never' }],],
  use: {
    browserName: 'chromium',
    ignoreHTTPSErrors: true,
    trace: 'on'
  }
});
