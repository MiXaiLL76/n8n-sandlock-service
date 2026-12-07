import { test, expect } from '@playwright/test';
import './matchers';
import {
  COMPOSE_SERVICE,
  HAS_COMPOSE,
  NEEDS_COMPOSE,
  apiRequest,
  compose,
  createSandbox,
  daemonOf,
  deleteSandbox,
  downloadFile,
  execWithTransientRetry,
  processesWith,
  serviceProcesses,
  serviceShell,
  serviceStartedAt,
  uploadFile,
  waitForHealthy,
} from './helpers';

// No sandbox process outlives the service. After a start, every sandbox on
// disk is stopped and the next request starts it. Rows 7.5 and 7.6 of
// feat_sandlock_testing.md.

const uniqueSleep = () => `sleep 86400.${Math.floor(Math.random() * 1_000_000)}`;

// Makes a sandbox with a file and a process that left the process group of
// its daemon.
async function sandboxWithFileAndProcess(marker: string): Promise<string> {
  const id = await createSandbox();
  await uploadFile(id, '/home/user/kept.txt', 'kept over the restart');
  const started = await execWithTransientRetry(id, `setsid ${marker} >/dev/null 2>&1 & sleep 1; echo started`);
  expect(started).toHaveSucceeded();
  expect(processesWith(marker), 'the background process must run').toHaveLength(1);
  expect(daemonOf(id), 'the daemon must run').toBeDefined();
  return id;
}

// The sandbox has no process after the start of the service, keeps its files
// and its row, and the next request starts its daemon.
async function expectStoppedThenWakes(
  request: import('@playwright/test').APIRequestContext,
  id: string,
  marker: string,
): Promise<void> {
  expect(processesWith(marker), 'no sandbox process must outlive the service').toEqual([]);
  expect(daemonOf(id), 'no daemon must run before the first request').toBeUndefined();
  expect((await apiRequest(request, 'GET', `/sandboxes/${id}`)).status).toBe(200);

  const woke = await execWithTransientRetry(id, 'cat "$HOME/kept.txt"', { retryWindowMs: 30_000 });
  expect(woke).toHaveSucceeded();
  expect(woke.stdout.trim()).toBe('kept over the restart');
  expect(await downloadFile(id, '/home/user/kept.txt')).toBe('kept over the restart');
  expect(daemonOf(id), 'the request must start the daemon').toBeDefined();
}

test.describe('Service restart', () => {
  test.skip(!HAS_COMPOSE, NEEDS_COMPOSE);
  test.describe.configure({ timeout: 180_000 });

  test('7.5 files survive a restart, and the next request wakes the sandbox', async ({ request }) => {
    const marker = uniqueSleep();
    const id = await sandboxWithFileAndProcess(marker);
    try {
      // SIGTERM: the service drains its requests and stops its sandboxes.
      compose(['restart', COMPOSE_SERVICE]);
      await waitForHealthy();
      await expectStoppedThenWakes(request, id, marker);
    } finally {
      await deleteSandbox(id);
    }
  });

  test('7.6 the service comes back after it is killed, and the sandbox with it', async ({ request }) => {
    const marker = uniqueSleep();
    const id = await sandboxWithFileAndProcess(marker);
    try {
      const service = serviceProcesses().find((process) =>
        process.command.startsWith('/usr/local/bin/sandbox-service'),
      );
      expect(service, 'expected to find the service process').toBeDefined();
      const startedAt = serviceStartedAt();
      try {
        serviceShell(`kill -9 ${service!.pid}`);
      } catch {
        // The container ends with the service, and `docker compose exec` with it.
      }

      // The restart policy of compose.yaml starts the container again.
      await expect.poll(serviceStartedAt, { timeout: 60_000 }).not.toBe(startedAt);
      await waitForHealthy();
      await expectStoppedThenWakes(request, id, marker);
    } finally {
      await deleteSandbox(id);
    }
  });
});
