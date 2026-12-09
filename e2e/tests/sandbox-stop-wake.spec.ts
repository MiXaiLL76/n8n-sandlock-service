import { expect, test } from '@playwright/test';
import './matchers';
import {
  HAS_COMPOSE,
  apiRequest,
  createSandbox,
  daemonOf,
  deleteSandbox,
  downloadFile,
  exec,
  execWithTransientRetry,
  processesWith,
  uploadFile,
  waitForSandboxStatus,
} from './helpers';
import { parseCounter } from './metrics-helpers';

test.describe.configure({ timeout: 120_000 });

// The API has no stop request: the idle sweeper is what stops a sandbox. The
// idle phase of e2e/run.sh stops a sandbox after 3s and deletes it 15s after
// its last request, so each check after the stop must be quick.
test.describe('idle stop / wake', () => {
  test.skip(!process.env.E2E_IDLE, 'needs the short idle times of the idle phase of e2e/run.sh');

  test('a stop kills every process and keeps the files; the next request wakes the sandbox', async ({
    request,
  }) => {
    const id = await createSandbox();
    try {
      await uploadFile(id, '/home/user/kept.txt', 'kept over the stop');
      // A process in its own session, which a kill of the process group of the
      // daemon does not reach. `sleep 1` keeps the shell until it started.
      const marker = `86400.${Date.now() % 100000}`;
      const started = await execWithTransientRetry(
        id,
        `setsid sleep ${marker} >/dev/null 2>&1 & sleep 1; echo started`,
      );
      expect(started).toHaveSucceeded();
      if (HAS_COMPOSE) {
        expect(processesWith(`sleep ${marker}`), 'the background process must run').toHaveLength(1);
        expect(daemonOf(id), 'the daemon must run').toBeDefined();
      }

      await waitForSandboxStatus(request, id, 'stopped', 60_000);
      if (HAS_COMPOSE) {
        expect(processesWith(`sleep ${marker}`), 'a stop must kill the background process').toEqual([]);
        expect(daemonOf(id), 'a stop must kill the daemon').toBeUndefined();
      }

      const woke = await execWithTransientRetry(id, 'echo after-wake');
      expect(woke).toHaveSucceeded();
      expect(woke.stdout.trim()).toBe('after-wake');
      expect(await downloadFile(id, '/home/user/kept.txt')).toBe('kept over the stop');

      const running = await apiRequest(request, 'GET', `/sandboxes/${id}`);
      expect(running.status).toBe(200);
      expect(((await running.json()) as { status?: string }).status).toBe('running');
    } finally {
      await deleteSandbox(id);
    }
  });

  test('the runner counts the stop and the wake', async ({ request }) => {
    const operations = 'sandbox_container_operations_total';
    const stopLabels = { role: 'runner', operation: 'stop', result: 'success' };
    const wakeLabels = { role: 'runner', operation: 'ensure_running', result: 'success' };
    const scrape = async () => {
      const resp = await request.get('/metrics');
      expect(resp.status()).toBe(200);
      return resp.text();
    };

    const before = await scrape();
    const id = await createSandbox();
    try {
      await waitForSandboxStatus(request, id, 'stopped', 60_000);
      expect(parseCounter(await scrape(), operations, stopLabels)).toBeGreaterThanOrEqual(
        parseCounter(before, operations, stopLabels) + 1,
      );

      expect(await execWithTransientRetry(id, 'echo metrics-wake')).toHaveSucceeded();
      expect(parseCounter(await scrape(), operations, wakeLabels)).toBeGreaterThanOrEqual(
        parseCounter(before, operations, wakeLabels) + 1,
      );
    } finally {
      await deleteSandbox(id);
    }
  });

  // The policy of a sandbox is made again at each start, so this is where an
  // egress mode that only the first start got would be lost.
  test('egress none survives a stop and wake', async ({ request }) => {
    const id = await createSandbox({ egress: 'none' });
    const directBlocked = '! curl -s -o /dev/null --connect-timeout 3 http://1.1.1.1:80/';
    try {
      expect(await execWithTransientRetry(id, directBlocked)).toHaveSucceeded();
      await waitForSandboxStatus(request, id, 'stopped', 60_000);

      expect(await execWithTransientRetry(id, 'echo after-wake')).toHaveSucceeded();
      expect(await exec(id, directBlocked), 'expected no network after the wake').toHaveSucceeded();
      const record = await apiRequest(request, 'GET', `/sandboxes/${id}`);
      expect(((await record.json()) as { egress?: string }).egress).toBe('none');
    } finally {
      await deleteSandbox(id);
    }
  });
});
