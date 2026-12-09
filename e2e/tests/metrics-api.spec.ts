import { test, expect } from '@playwright/test';
import { createSandbox, deleteSandbox } from './helpers';
import { parseCounter } from './metrics-helpers';
// e2e/run.sh sets SANDBOX_API_METRICS_ENABLED=true, so /metrics is served and
// needs no X-Api-Key. The API and the runner are one process: the metrics of
// both are on this endpoint, told apart by the `role` label.

test.describe('Metrics endpoint', () => {
  test('is served without X-Api-Key and returns the API and runner families', async ({ request }) => {
    const resp = await request.get('/metrics');
    expect(resp.status()).toBe(200);

    const body = await resp.text();
    const expected = [
      'sandbox_http_requests_total',
      'sandbox_http_request_duration_seconds',
      'sandbox_sandbox_operations_total',
      'sandbox_sandboxes_active',
      'sandbox_container_operations_total',
      'sandbox_container_operation_duration_seconds',
      'go_goroutines',
      'process_start_time_seconds',
      'role="api"',
      'role="runner"',
    ];
    for (const name of expected) {
      expect(body).toContain(name);
    }
  });

  test('records sandbox lifecycle operations of the API and of the runner', async ({ request }) => {
    const counters = (body: string) => ({
      apiCreates: parseCounter(body, 'sandbox_sandbox_operations_total', {
        role: 'api',
        operation: 'create',
        result: 'success',
      }),
      apiDeletes: parseCounter(body, 'sandbox_sandbox_operations_total', {
        role: 'api',
        operation: 'delete',
        result: 'success',
      }),
      runnerCreates: parseCounter(body, 'sandbox_container_operations_total', {
        role: 'runner',
        operation: 'create',
        result: 'success',
      }),
      runnerDeletes: parseCounter(body, 'sandbox_container_operations_total', {
        role: 'runner',
        operation: 'delete',
        result: 'success',
      }),
    });
    const before = counters(await scrape(request));

    const id = await createSandbox();
    await deleteSandbox(id);

    // Each counter is incremented before its response is sent, so the next
    // scrape shows it.
    const after = counters(await scrape(request));
    expect(after.apiCreates).toBeGreaterThan(before.apiCreates);
    expect(after.apiDeletes).toBeGreaterThan(before.apiDeletes);
    expect(after.runnerCreates).toBeGreaterThan(before.runnerCreates);
    expect(after.runnerDeletes).toBeGreaterThan(before.runnerDeletes);
  });
});

async function scrape(request: import('@playwright/test').APIRequestContext): Promise<string> {
  const resp = await request.get('/metrics');
  expect(resp.status()).toBe(200);
  return resp.text();
}
