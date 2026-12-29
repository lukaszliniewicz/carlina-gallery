import { defineConfig } from '@playwright/test';

// Runs against a gallery that was just installed with "docker compose up".
export default defineConfig({
  testDir: './installation',
  outputDir: '../var/installation',
  workers: 1,
  retries: 0,
  timeout: 180_000,
  expect: { timeout: 30_000 },
  reporter: 'list',
  use: {
    baseURL: process.env.GALLERY_URL ?? 'http://localhost:8088',
    // The test of the proxy has a certificate that no browser knows.
    ignoreHTTPSErrors: Boolean(process.env.GALLERY_URL),
    viewport: { width: 1440, height: 900 },
    actionTimeout: 15_000,
    navigationTimeout: 30_000,
    screenshot: 'only-on-failure',
  },
});
