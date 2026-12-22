import { APIRequestContext, expect } from '@playwright/test';
import * as http from 'node:http';
import * as https from 'node:https';
import {
  SandboxClient,
  SandboxServiceError,
  type CreateSandboxOptions,
  type EgressMode,
  type ExecResult,
} from '@n8n/sandbox-client';
import { execFile, execFileSync } from 'node:child_process';
import { promisify } from 'node:util';

/** Admin key from env (SANDBOX_API_KEYS). Used to mint tenant keys. */
export const ADMIN_API_KEY = process.env.SANDBOX_API_KEY || 'test';
/** Provisioner key (SANDBOX_API_PROVISIONER_KEYS): tenant create, limit update and delete only. */
export const PROVISIONER_API_KEY = process.env.SANDBOX_API_PROVISIONER_KEY || 'provisioner-test';
export const BASE_URL = process.env.BASE_URL || 'http://localhost:8080';

let tenantApiKey: string | null = null;
let tenantMintPromise: Promise<string> | null = null;

/** Admin SandboxClient (SANDBOX_API_KEYS). */
export function adminClient(baseUrl: string = BASE_URL): SandboxClient {
  return new SandboxClient({ baseUrl, apiKey: ADMIN_API_KEY });
}

/** SandboxClient for an explicit base URL and API key. */
export function apiClient(baseUrl: string, apiKey: string): SandboxClient {
  return new SandboxClient({ baseUrl, apiKey });
}

/**
 * Tenant SandboxClient using the minted process key.
 * Call ensureTenantAuth / getApiKey first.
 */
export function tenantClient(baseUrl: string = BASE_URL): SandboxClient {
  if (!tenantApiKey) {
    throw new Error('tenantClient: call ensureTenantAuth()/getApiKey() first');
  }
  return apiClient(baseUrl, tenantApiKey);
}

/**
 * Process-wide tenant client for BASE_URL (or the mint URL). Assigned by
 * ensureTenantAuth / getApiKey; do not use before that.
 */
export let client!: SandboxClient;

async function mintTenantApiKey(mintBaseUrl: string = BASE_URL): Promise<string> {
  const res = await fetch(`${mintBaseUrl}/admin/tenants`, {
    method: 'POST',
    headers: {
      'X-Api-Key': ADMIN_API_KEY,
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({ name: `e2e-${process.pid}-${Date.now()}` }),
  });
  if (!res.ok) {
    throw new Error(`mint tenant API key failed: ${res.status} ${await res.text()}`);
  }
  const body = (await res.json()) as {
    tenant: { id: string };
    key: { api_key: string };
  };
  tenantApiKey = body.key.api_key;
  client = apiClient(mintBaseUrl, tenantApiKey);
  return tenantApiKey;
}

/** Resolves the tenant API key used for sandbox traffic (mints once per process). */
export async function getApiKey(mintBaseUrl?: string): Promise<string> {
  if (tenantApiKey) return tenantApiKey;
  if (!tenantMintPromise) {
    tenantMintPromise = mintTenantApiKey(mintBaseUrl ?? BASE_URL).catch((err) => {
      tenantMintPromise = null;
      throw err;
    });
  }
  return tenantMintPromise;
}

export async function ensureTenantAuth(mintBaseUrl?: string): Promise<void> {
  await getApiKey(mintBaseUrl);
}

export type { ExecResult };

async function headers(extra?: Record<string, string>): Promise<Record<string, string>> {
  return { 'X-Api-Key': await getApiKey(), ...extra };
}

/**
 * Options for the e2e createSandbox helpers. The SDK requires `egress`; the
 * suite defaults it to `public`, the policy every test predating egress modes
 * was written against.
 */
export type E2ECreateSandboxOptions = Omit<CreateSandboxOptions, 'egress'> & {
  egress?: EgressMode;
};

export const withDefaultEgress = (options?: E2ECreateSandboxOptions): CreateSandboxOptions => ({
  ...options,
  egress: options?.egress ?? 'public',
});

export async function createSandbox(options?: E2ECreateSandboxOptions): Promise<string> {
  await ensureTenantAuth();
  const record = await client.createSandbox(withDefaultEgress(options));
  return record.id;
}

function isTransientCreateError(err: unknown): boolean {
  const status = (err as { status?: number })?.status;
  if (status === 503 || status === 500) {
    return true;
  }
  const msg = String((err as Error)?.message || '').toLowerCase();
  return (
    msg.includes('timeout waiting for daemon') ||
    msg.includes('connect to daemon') ||
    msg.includes('daemon temporarily unavailable') ||
    msg.includes('internal server error')
  );
}

export async function createSandboxWithRetry(maxAttempts = 5): Promise<string> {
  let lastErr: unknown;
  for (let i = 0; i < maxAttempts; i++) {
    try {
      return await createSandbox();
    } catch (err) {
      lastErr = err;
      const retry = isTransientCreateError(err) && i < maxAttempts - 1;
      if (!retry) {
        throw err;
      }
      await new Promise((r) => setTimeout(r, 2500));
    }
  }
  throw lastErr instanceof Error ? lastErr : new Error(String(lastErr));
}

export async function deleteSandbox(id: string, c?: SandboxClient): Promise<void> {
  await ensureTenantAuth();
  try {
    await (c ?? client).deleteSandbox(id);
  } catch (err) {
    // Idempotent cleanup: the row may already be gone after a retried DELETE
    // whose first attempt succeeded.
    if (err instanceof SandboxServiceError && err.status === 404) return;
    throw err;
  }
}

/**
 * Mints a tenant with `max_sandboxes: quota`, sends `creates` creates for it at
 * once, and expects exactly `quota` of them to be created and the rest refused
 * with 403. Removes the tenant and whatever it ended up with afterwards.
 */
export async function expectParallelCreatesStopAtQuota(quota: number, creates: number): Promise<void> {
  const minted = await fetch(`${BASE_URL}/admin/tenants`, {
    method: 'POST',
    headers: { 'X-Api-Key': ADMIN_API_KEY, 'Content-Type': 'application/json' },
    body: JSON.stringify({ name: `e2e-quota-${process.pid}-${Date.now()}`, max_sandboxes: quota }),
  });
  expect(minted.status).toBe(201);
  const body = (await minted.json()) as { tenant: { id: string }; key: { api_key: string } };
  const tenant = { 'X-Api-Key': body.key.api_key, 'Content-Type': 'application/json' };
  const listIds = async (): Promise<string[]> => {
    const resp = await fetch(`${BASE_URL}/sandboxes`, { headers: tenant });
    expect(resp.status).toBe(200);
    return ((await resp.json()) as Array<{ id: string }>).map((s) => s.id).sort();
  };
  // A 503 means nothing was created. Repeat those; they say nothing about the
  // quota. Not a 500: a save-time refusal wrongly answered with 500 would pass
  // on the retry, refused by the early check.
  const create = async (): Promise<Response> => {
    for (let attempt = 1; ; attempt++) {
      const resp = await fetch(`${BASE_URL}/sandboxes`, {
        method: 'POST',
        headers: tenant,
        body: '{}',
      });
      if (resp.status !== 503 || attempt === 20) return resp;
      await resp.text();
      await new Promise((r) => setTimeout(r, 100));
    }
  };

  let passed = false;
  try {
    const responses = await Promise.all(Array.from({ length: creates }, () => create()));
    const created: string[] = [];
    for (const resp of responses) {
      const json = (await resp.json()) as { id?: string; error?: string };
      if (resp.status === 201) {
        created.push(json.id as string);
        continue;
      }
      expect(resp.status, JSON.stringify(json)).toBe(403);
      expect(json.error).toContain('quota exceeded');
    }
    expect(created).toHaveLength(quota);
    expect(await listIds()).toEqual(created.sort());
    passed = true;
  } finally {
    // Remove everything the tenant ended up with, then the tenant. A failed
    // cleanup fails a passing test, but never hides why a test failed.
    const problems: string[] = [];
    const remove = async (url: string, headers: Record<string, string>) => {
      try {
        const resp = await fetch(url, { method: 'DELETE', headers });
        if (resp.status !== 204 && resp.status !== 404) {
          problems.push(`DELETE ${url}: ${resp.status} ${await resp.text()}`);
        }
      } catch (err) {
        problems.push(`DELETE ${url}: ${err}`);
      }
    };
    const ids = await listIds().catch((err) => {
      problems.push(`list sandboxes: ${err}`);
      return [] as string[];
    });
    await Promise.all(ids.map((id) => remove(`${BASE_URL}/sandboxes/${id}`, tenant)));
    await remove(`${BASE_URL}/admin/tenants/${body.tenant.id}`, { 'X-Api-Key': ADMIN_API_KEY });
    if (problems.length > 0) {
      const msg = `cleanup of tenant ${body.tenant.id} failed: ${problems.join('; ')}`;
      if (passed) throw new Error(msg);
      console.warn(msg);
    }
  }
}

export async function exec(
  id: string,
  command: string,
  opts?: { env?: Record<string, string>; workdir?: string; timeoutMs?: number },
): Promise<ExecResult> {
  await ensureTenantAuth();
  return client.exec(id, {
    command,
    env: opts?.env,
    workdir: opts?.workdir,
    timeoutMs: opts?.timeoutMs,
  });
}

function isTransientExecError(err: unknown): boolean {
  const status = (err as { status?: number })?.status;
  if (status === 503) {
    return true;
  }
  const msg = String((err as Error)?.message || '').toLowerCase();
  return (
    msg.includes('internal server error') ||
    msg.includes('daemon temporarily unavailable') ||
    msg.includes('sandbox temporarily unavailable') ||
    msg.includes('sandbox exec stream ended without an exit event')
  );
}

export async function execWithTransientRetry(
  id: string,
  command: string,
  opts?: { env?: Record<string, string>; workdir?: string; timeoutMs?: number; retryWindowMs?: number },
  c?: SandboxClient,
): Promise<ExecResult> {
  await ensureTenantAuth();
  const active = c ?? client;
  const deadlineMs = opts?.retryWindowMs ?? 12_000;
  const deadline = Date.now() + deadlineMs;
  let lastErr: unknown;
  while (Date.now() < deadline) {
    try {
      return await active.exec(id, {
        command,
        env: opts?.env,
        workdir: opts?.workdir,
        timeoutMs: opts?.timeoutMs,
      });
    } catch (err) {
      lastErr = err;
      if (!isTransientExecError(err)) {
        throw err;
      }
      await new Promise((r) => setTimeout(r, 200));
    }
  }
  throw new Error(`exec did not recover within ${deadlineMs}ms: ${String(lastErr)}`);
}

export async function uploadFile(
  id: string,
  path: string,
  content: string | Buffer,
): Promise<void> {
  await ensureTenantAuth();
  const filePath = path.startsWith('/') ? path : `/${path}`;
  await client.writeFile(id, filePath, content);
}

export async function downloadFile(
  id: string,
  path: string,
): Promise<string> {
  await ensureTenantAuth();
  const filePath = path.startsWith('/') ? path : `/${path}`;
  const buf = await client.readFile(id, filePath);
  return buf.toString('utf-8');
}

/**
 * Starts an exec via a streaming HTTP request, reads until the started event
 * arrives, then destroys the response (simulating a client disconnect).
 * Returns the exec_id from the started event.
 */
export async function startAndDisconnect(sandboxId: string, command: string): Promise<string> {
  const apiKey = await getApiKey();
  return new Promise((resolve, reject) => {
    const url = new URL(`${BASE_URL}/sandboxes/${sandboxId}/executions`);
    const reqFn = url.protocol === 'https:' ? https.request : http.request;
    const body = JSON.stringify({ command });
    let resolved = false;

    const req = reqFn(
      url,
      {
        method: 'POST',
        headers: {
          'X-Api-Key': apiKey,
          'Content-Type': 'application/json',
          'Content-Length': Buffer.byteLength(body).toString(),
        },
      },
      (res) => {
        let buffer = '';
        const onData = (chunk: Buffer) => {
          buffer += chunk.toString('utf-8');
          let idx = buffer.indexOf('\n');
          while (idx !== -1) {
            const line = buffer.slice(0, idx).trim();
            buffer = buffer.slice(idx + 1);
            if (line.length > 0) {
              const event = JSON.parse(line);
              if (event.type === 'started' && event.exec_id) {
                resolved = true;
                res.removeListener('data', onData);
                res.destroy();
                resolve(event.exec_id as string);
                return;
              }
            }
            idx = buffer.indexOf('\n');
          }
        };
        res.on('data', onData);
        res.on('end', () => {
          if (!resolved) reject(new Error('stream ended without started event'));
        });
        res.on('error', (err) => {
          if (!resolved) {
            console.error('startAndDisconnect stream error:', err);
            reject(err);
          }
        });
      },
    );

    req.on('error', reject);
    req.write(body);
    req.end();
  });
}

export async function apiRequest(
  request: APIRequestContext,
  method: string,
  path: string,
  opts?: { data?: unknown; rawHeaders?: Record<string, string> },
): Promise<{
  status: number;
  body: string;
  headers: Record<string, string>;
  json: () => Promise<unknown>;
}> {
  const h = opts?.rawHeaders ?? (await headers({ 'Content-Type': 'application/json' }));
  const resp = await request.fetch(path, {
    method,
    headers: h,
    data: opts?.data,
  });
  const body = await resp.text();
  return {
    status: resp.status(),
    body,
    // Playwright lowercases response header names.
    headers: resp.headers(),
    json: () => Promise.resolve(JSON.parse(body)),
  };
}

/** Poll GET /sandboxes/{id} until status matches (GET does not bump last_active_at). */
export async function waitForSandboxStatus(
  request: APIRequestContext,
  id: string,
  status: string,
  timeoutMs = 90_000,
): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const res = await apiRequest(request, 'GET', `/sandboxes/${id}`);
    if (res.status === 200) {
      const j = (await res.json()) as { status?: string };
      if (j.status === status) return;
    }
    await new Promise((r) => setTimeout(r, 500));
  }
  const last = await apiRequest(request, 'GET', `/sandboxes/${id}`);
  if (last.status === 404) {
    throw new Error(`sandbox ${id} was deleted before reaching status ${status}`);
  }
  const j = (await last.json()) as { status?: string };
  expect(j.status).toBe(status);
}

/** Poll until sandbox row is gone (404). */
export async function waitForSandbox404(
  request: APIRequestContext,
  id: string,
  timeoutMs = 90_000,
): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const res = await apiRequest(request, 'GET', `/sandboxes/${id}`);
    if (res.status === 404) return;
    await new Promise((r) => setTimeout(r, 500));
  }
  const last = await apiRequest(request, 'GET', `/sandboxes/${id}`);
  expect(last.status).toBe(404);
}

// --- Internet access of a sandbox ------------------------------------------

/**
 * The proxy that a command in a sandbox uses to reach the internet
 * (E2E_SANDBOX_PROXY). Empty when sandboxes reach the internet directly.
 */
export const SANDBOX_PROXY = process.env.E2E_SANDBOX_PROXY || '';

/** True when a sandbox reaches public addresses and public DNS without a proxy. */
export const DIRECT_INTERNET = SANDBOX_PROXY === '';

/** The `env` of an execution whose command needs the internet. */
export function internetEnv(): Record<string, string> | undefined {
  if (!SANDBOX_PROXY) return undefined;
  return {
    http_proxy: SANDBOX_PROXY,
    https_proxy: SANDBOX_PROXY,
    HTTP_PROXY: SANDBOX_PROXY,
    HTTPS_PROXY: SANDBOX_PROXY,
  };
}

// --- The real home directory -----------------------------------------------

/** The data directory of the service in its container. */
export const DATA_DIR = process.env.E2E_DATA_DIR || '/var/lib/sandbox';

/** The directory of a sandbox in the container of the service. */
export const sandboxDir = (id: string) => `${DATA_DIR}/sandboxes/${id}`;

/**
 * The home of a sandbox in requests and in the output of commands. The service
 * maps it to the real home, and maps the real home back in the output.
 */
export const CONTRACT_HOME = '/home/user';

/** The real home of a sandbox. A command can name it, and a file holds it. */
export const realHome = (id: string) => `${sandboxDir(id)}/home`;

// --- The container of the service ------------------------------------------

/**
 * True when e2e/run.sh started the service. The run then has the Compose
 * variables, and a test can look into the container.
 */
export const HAS_COMPOSE = process.env.E2E_COMPOSE === '1';

export const NEEDS_COMPOSE = 'needs the Compose service of e2e/run.sh';

export const COMPOSE_SERVICE = 'sandbox-service';

/** Runs `docker compose` for the e2e project and returns its output. */
export function compose(args: string[]): string {
  return execFileSync('docker', ['compose', ...args], {
    stdio: ['ignore', 'pipe', 'pipe'],
    encoding: 'utf8',
  });
}

/** Runs a shell command in the container of the service, outside every sandbox. */
export function serviceShell(command: string): string {
  return compose(['exec', '-T', COMPOSE_SERVICE, 'sh', '-c', command]);
}

/** The same as serviceShell, but it does not block the test. */
export async function serviceShellAsync(command: string): Promise<string> {
  const { stdout } = await promisify(execFile)(
    'docker',
    ['compose', 'exec', '-T', COMPOSE_SERVICE, 'sh', '-c', command],
    { encoding: 'utf8' },
  );
  return stdout;
}

export type ServiceProcess = { pid: number; command: string };

/**
 * Every process in the container of the service: the service, the daemons and
 * the commands of all sandboxes. The image has no ps, so this reads /proc.
 */
export function serviceProcesses(): ServiceProcess[] {
  const out = serviceShell(
    'for p in /proc/[0-9]*; do echo "${p#/proc/} $(tr "\\0" " " < $p/cmdline 2>/dev/null)"; done',
  );
  return out
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line !== '')
    .map((line) => {
      const space = line.indexOf(' ');
      return space < 0
        ? { pid: Number(line), command: '' }
        : { pid: Number(line.slice(0, space)), command: line.slice(space + 1) };
    });
}

/** The processes whose command line contains text. */
export const processesWith = (text: string): ServiceProcess[] =>
  serviceProcesses().filter((process) => process.command.includes(text));

/** The daemon of a sandbox, if it runs. Its command line names the sandbox. */
export const daemonOf = (id: string): ServiceProcess | undefined =>
  processesWith(`${sandboxDir(id)}/run/daemon.sock`).find((process) =>
    process.command.includes('sandbox-daemon'),
  );

/** The log of the service from the given time on. */
export function serviceLogSince(since: Date): string {
  return compose(['logs', '--no-log-prefix', '--since', since.toISOString(), COMPOSE_SERVICE]);
}

/** Runs `docker inspect` with a format on the container of the service. */
function inspectService(format: string): string {
  const id = compose(['ps', '--all', '-q', COMPOSE_SERVICE]).trim();
  return execFileSync('docker', ['inspect', '--format', format, id], { encoding: 'utf8' }).trim();
}

/** The IPv4 address of the container of the service on the Compose network. */
export function serviceAddress(): string {
  return inspectService('{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}').split(/\s+/)[0];
}

/** The time of the last start of the container of the service. */
export function serviceStartedAt(): string {
  return inspectService('{{.State.StartedAt}}');
}

/** Waits until /healthz answers. */
export async function waitForHealthy(timeoutMs = 90_000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  let last = '';
  while (Date.now() < deadline) {
    try {
      const res = await fetch(`${BASE_URL}/healthz`);
      if (res.ok) return;
      last = `status ${res.status}`;
    } catch (err) {
      last = String(err);
    }
    await new Promise((r) => setTimeout(r, 250));
  }
  throw new Error(`the service did not become healthy within ${timeoutMs}ms: ${last}`);
}
