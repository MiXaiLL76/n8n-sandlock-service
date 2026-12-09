import { defineConfig } from '@playwright/test';

// These specs need a service with short idle times, which stop the sandboxes
// of the other specs. e2e/run.sh runs each project against its own settings.
const idleSpecs = ['**/sandbox-idle-ttl.spec.ts', '**/sandbox-ephemeral.spec.ts', '**/sandbox-stop-wake.spec.ts'];

export default defineConfig({
  testDir: './tests',
  timeout: 60_000,
  retries: 0,
  workers: 1,
  maxFailures: 1,
  use: {
    baseURL: process.env.BASE_URL || 'http://localhost:8080',
  },
  projects: [
    { name: 'main', testIgnore: idleSpecs },
    { name: 'idle', testMatch: idleSpecs },
  ],
});
