import { test, expect } from '@playwright/test';
import './matchers';
import {
  apiRequest,
  client,
  createSandbox,
  execWithTransientRetry,
  waitForSandbox404,
  waitForSandboxStatus,
} from './helpers';

test.describe.configure({ timeout: 300_000 });

test.describe('idle stop / wake / delete', () => {
  test.skip(!process.env.E2E_IDLE, 'needs the short idle times of the idle phase of e2e/run.sh');

  test('stop after idle, exec wakes, then row is deleted', async ({ request }) => {
    const id = await createSandbox();

    // The idle phase: stop_after=3s, delete_after=15s. Both add the 2s activity
    // lag (twice the 1s write interval), and a delete waits it twice.
    await waitForSandboxStatus(request, id, 'stopped', 120_000);

    const execRes = await execWithTransientRetry(id, 'echo wake');
    expect(execRes).toHaveSucceeded();

    // delete_after + buffer + sweep from the last activity (the wake).
    await waitForSandbox404(request, id, 120_000);
  });

  // An exec stream that is still open counts as activity, so a command longer
  // than the idle stop window (3s) does not have its sandbox stopped under it.
  test('a command longer than the idle stop window keeps its sandbox running', async ({
    request,
  }) => {
    const id = await createSandbox();
    try {
      const seen = new Set<string>();
      let watching = true;
      const watch = (async () => {
        while (watching) {
          const res = await apiRequest(request, 'GET', `/sandboxes/${id}`);
          if (res.status === 200) seen.add(((await res.json()) as { status: string }).status);
          await new Promise((r) => setTimeout(r, 250));
        }
      })();
      const execRes = await execWithTransientRetry(id, 'sleep 10 && echo done').finally(() => {
        watching = false;
      });
      await watch;

      expect(execRes).toHaveSucceeded();
      expect(execRes.stdout.trim()).toBe('done');
      expect([...seen]).toEqual(['running']);
    } finally {
      await client.deleteSandbox(id).catch(() => undefined);
    }
  });
});
