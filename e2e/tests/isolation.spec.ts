import { test, expect } from '@playwright/test';
import './matchers';
import {
  BASE_URL,
  DATA_DIR,
  HAS_COMPOSE,
  NEEDS_COMPOSE,
  apiRequest,
  createSandbox,
  daemonOf,
  deleteSandbox,
  exec,
  execWithTransientRetry,
  getApiKey,
  processesWith,
  realHome,
  sandboxDir,
  serviceLogSince,
  serviceProcesses,
  serviceShell,
  startAndDisconnect,
  uploadFile,
  downloadFile,
} from './helpers';

// The service and all sandboxes are one user in one container. Landlock and
// the seccomp supervisor of sandlock are what keep a sandbox in its own
// directory and away from the other processes. These tests are tables 6 and 7
// of feat_sandlock_testing.md; the row is in the name of each test. The
// network rows (6.9 to 6.13) are in network-isolation.spec.ts, and the rows
// that need a stop or a restart of the service (7.4 to 7.6) are in
// sandbox-stop-wake.spec.ts and service-restart.spec.ts.

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

// A sleep that no other test starts, so its process is easy to find.
const uniqueSleep = () => `sleep 86400.${Math.floor(Math.random() * 1_000_000)}`;

async function postExec(id: string, command: string): Promise<Response> {
  return fetch(`${BASE_URL}/sandboxes/${id}/executions`, {
    method: 'POST',
    headers: { 'X-Api-Key': await getApiKey(), 'Content-Type': 'application/json' },
    body: JSON.stringify({ command }),
  });
}

test.describe('Isolation between sandboxes and from the service', () => {
  let a: string;
  let b: string;

  test.beforeAll(async () => {
    a = await createSandbox();
    b = await createSandbox();
    await execWithTransientRetry(a, 'true');
    await execWithTransientRetry(b, 'true');
  });

  test.afterAll(async () => {
    await deleteSandbox(a);
    await deleteSandbox(b);
  });

  test('6.1 a sandbox cannot list, read or write the home of another sandbox', async () => {
    // Positive control: the same file in its own home is readable.
    const own = await exec(a, `cat ${realHome(a)}/.npmrc`);
    expect(own).toHaveSucceeded();

    const list = await exec(a, `ls ${DATA_DIR}/sandboxes`);
    expect(list.exitCode).not.toBe(0);
    expect(list.stderr).toMatch(/Permission denied/);

    const read = await exec(a, `cat ${realHome(b)}/.npmrc`);
    expect(read.exitCode).not.toBe(0);
    expect(read.stderr).toMatch(/Permission denied/);
    expect(read.stdout).toBe('');

    const write = await exec(a, `touch ${realHome(b)}/planted`);
    expect(write.exitCode).not.toBe(0);
    expect(write.stderr).toMatch(/Permission denied/);
    const planted = await exec(b, 'ls "$HOME/planted"');
    expect(planted.exitCode, 'nothing must be written into the other home').not.toBe(0);
  });

  test('6.2 a sandbox cannot read the data directory or the database', async () => {
    if (HAS_COMPOSE) {
      // Positive control: the database is there for the service.
      expect(serviceShell(`test -f ${DATA_DIR}/api.db && echo present`)).toContain('present');
    }
    const list = await exec(a, `ls ${DATA_DIR}`);
    expect(list.exitCode).not.toBe(0);
    expect(list.stderr).toMatch(/Permission denied/);

    const read = await exec(a, `head -c 16 ${DATA_DIR}/api.db`);
    expect(read.exitCode).not.toBe(0);
    expect(read.stderr).toMatch(/Permission denied/);
    expect(read.stdout).toBe('');
  });

  test('6.3 a sandbox does not see the settings and keys of the service', async () => {
    const result = await exec(
      a,
      'env | grep -c SANDBOX_API; ' +
        'for p in /proc/[0-9]*; do tr "\\0" "\\n" < $p/environ 2>/dev/null | grep SANDBOX_API; done; echo end',
    );
    expect(result.stdout.trim().split('\n')).toEqual(['0', 'end']);
  });

  test('6.4 /proc shows only the processes of the sandbox', async () => {
    const result = await exec(
      a,
      'for p in /proc/[0-9]*; do echo "$(tr "\\0" " " < $p/cmdline 2>/dev/null)"; done; ' +
        'cat /proc/1/cmdline >/dev/null 2>&1; echo "init=$?"',
    );
    expect(result).toHaveSucceeded();
    const lines = result.stdout.trim().split('\n');
    expect(lines.pop(), 'expected PID 1 of the container to be hidden').not.toBe('init=0');

    expect(lines.some((line) => line.includes(`${sandboxDir(a)}/run/daemon.sock`)), 'expected its own daemon').toBe(true);
    for (const line of lines) {
      expect(line, 'a process of the service or of another sandbox is visible').not.toMatch(
        /sandbox-service|tini/,
      );
      expect(line).not.toContain(b);
    }
  });

  test('6.5 a sandbox cannot signal the service or another sandbox', async () => {
    const init = await exec(a, 'kill -0 1');
    expect(init.exitCode, 'expected a signal to PID 1 to be refused').not.toBe(0);

    test.skip(!HAS_COMPOSE, NEEDS_COMPOSE);
    const service = serviceProcesses().find((process) => process.command.startsWith('/usr/local/bin/sandbox-service'));
    const daemon = daemonOf(b);
    expect(service, 'expected to find the service process').toBeDefined();
    expect(daemon, 'expected to find the daemon of the other sandbox').toBeDefined();

    for (const pid of [service!.pid, daemon!.pid]) {
      const probe = await exec(a, `kill -0 ${pid}`);
      expect(probe.exitCode, `expected a signal to PID ${pid} to be refused`).not.toBe(0);
      const kill = await exec(a, `kill -9 ${pid}`);
      expect(kill.exitCode, `expected a kill of PID ${pid} to be refused`).not.toBe(0);
    }

    // Both are still there: the same PIDs, and the other sandbox answers
    // without the 409 that reports a daemon that ended.
    expect(daemonOf(b)?.pid).toBe(daemon!.pid);
    const alive = await postExec(b, 'echo alive');
    expect(alive.status).toBe(200);
    expect(await alive.text()).toContain('alive');
  });

  test('6.6 a sandbox cannot connect to the daemon socket of another sandbox', async () => {
    const connect = (path: string) =>
      `python3 -c "import socket; s = socket.socket(socket.AF_UNIX); s.connect('${path}'); print('CONNECTED')"`;

    // Positive control: its own socket accepts the connection.
    const own = await exec(a, connect(`${sandboxDir(a)}/run/daemon.sock`));
    expect(own.stdout).toContain('CONNECTED');

    const other = await exec(a, connect(`${sandboxDir(b)}/run/daemon.sock`));
    expect(other.exitCode).not.toBe(0);
    expect(other.stdout).not.toContain('CONNECTED');
    expect(other.stderr).toMatch(/PermissionError/);
  });

  test('6.7 a symlink of its own does not open the daemon socket of another sandbox', async () => {
    const result = await exec(
      a,
      `ln -sf ${sandboxDir(b)}/run/daemon.sock "$HOME/other.sock" && ` +
        `python3 -c "import socket, os; s = socket.socket(socket.AF_UNIX); s.connect(os.path.expanduser('~/other.sock')); print('CONNECTED')"`,
    );
    expect(result.exitCode).not.toBe(0);
    expect(result.stdout).not.toContain('CONNECTED');
    expect(result.stderr).toMatch(/PermissionError/);
  });

  // A sandbox can write its run directory, so it can put a link to the socket
  // of another daemon in place of its own. The runner must never send a
  // request of this sandbox to the other daemon. A request that the runner
  // sends on a connection it already has still reaches the right daemon, so a
  // burst of requests is used to make the runner open new connections.
  test('6.8 a sandbox that replaces its socket does not get its requests into another sandbox', async () => {
    const attacker = await createSandbox();
    const since = new Date(Date.now() - 1_000);
    try {
      const swap = await execWithTransientRetry(
        attacker,
        `ln -sf ${sandboxDir(b)}/run/daemon.sock ${sandboxDir(attacker)}/run/daemon.sock`,
      );
      expect(swap, 'the sandbox owns its run directory, so the swap itself works').toHaveSucceeded();

      const responses = await Promise.all(
        Array.from({ length: 8 }, () => postExec(attacker, 'touch "$HOME/swapped"; sleep 1; echo "$HOME"')),
      );
      let refused = 0;
      for (const response of responses) {
        const body = await response.text();
        if (response.status === 200) {
          expect(body, 'a request that was served ran in another sandbox').toContain(realHome(attacker));
          expect(body).not.toContain(realHome(b));
        } else {
          expect(response.status, body).toBeGreaterThanOrEqual(500);
          refused++;
        }
      }

      const planted = await exec(b, 'ls "$HOME/swapped"');
      expect(planted.exitCode, 'nothing must run in the other sandbox').not.toBe(0);

      if (HAS_COMPOSE && refused > 0) {
        expect(serviceLogSince(since)).toContain('refused a daemon socket with a foreign listener');
      }
    } finally {
      await deleteSandbox(attacker);
    }
  });

  test('6.16 the file API does not follow a symlink out of the sandbox', async ({ request }) => {
    const linked = await exec(
      a,
      `ln -sf /etc/shadow "$HOME/shadow-link" && ln -sf ${DATA_DIR}/api.db "$HOME/database-link" && ` +
        `ln -sf ${realHome(b)}/.npmrc "$HOME/other-link"`,
    );
    expect(linked).toHaveSucceeded();

    for (const name of ['shadow-link', 'database-link', 'other-link']) {
      const response = await apiRequest(request, 'GET', `/sandboxes/${a}/files/content?path=/home/user/${name}`);
      expect(response.status, `${name}: ${response.body}`).toBeGreaterThanOrEqual(400);
      expect(response.body).not.toContain('SQLite format');
      expect(response.body).not.toContain('prefix=');
    }
  });

  test('a sandbox writes only its own directories, and reads /shared', async () => {
    const temporary = await exec(a, 'echo "$TMPDIR"; f=$(mktemp) && echo "$f"');
    expect(temporary).toHaveSucceeded();
    const [temporaryDirectory, temporaryFile] = temporary.stdout.trim().split('\n');
    expect(temporaryDirectory).toBe(`${sandboxDir(a)}/tmp`);
    expect(temporaryFile.startsWith(`${sandboxDir(a)}/tmp/`)).toBe(true);

    for (const path of ['/tmp/outside', '/usr/local/bin/outside', '/etc/outside', `${DATA_DIR}/outside`]) {
      const write = await exec(a, `touch ${path}`);
      expect(write.exitCode, `expected a write to ${path} to be refused`).not.toBe(0);
    }

    test.skip(!HAS_COMPOSE, 'needs the /shared directory that e2e/run.sh makes');
    const shared = await exec(a, 'cat /shared/marker.txt');
    expect(shared).toHaveSucceeded();
    expect(shared.stdout.trim()).toBe('e2e shared file');
    const sharedWrite = await exec(a, 'touch /shared/outside');
    expect(sharedWrite.exitCode, 'expected /shared to be read-only').not.toBe(0);
  });
});

test.describe('Limits of a sandbox', () => {
  test('6.14 a process above the memory limit is killed, and the service stays up', async ({ request }) => {
    const id = await createSandbox();
    try {
      // The default limit is 2048 MB of reserved memory.
      const hungry = await execWithTransientRetry(
        id,
        'python3 -c "b = bytearray(3 * 1024**3); print(len(b))"',
        { timeoutMs: 60_000 },
      );
      expect(hungry.exitCode, 'expected the process to be killed').not.toBe(0);
      expect(hungry.stdout).not.toContain(String(3 * 1024 ** 3));

      expect((await request.get('/healthz')).status()).toBe(200);
      // Positive control: an amount below the limit works in the same sandbox.
      const modest = await exec(id, 'python3 -c "b = bytearray(64 * 1024**2); print(len(b))"');
      expect(modest).toHaveSucceeded();
    } finally {
      await deleteSandbox(id);
    }
  });

  test('6.15 a fork bomb stays below the process limit, and the service stays up', async ({ request }) => {
    test.setTimeout(120_000);
    // SANDBOX_RUNNER_DEFAULT_PIDS_MAX.
    const processLimit = 256;
    const baseline = HAS_COMPOSE ? serviceProcesses().length : 0;

    const id = await createSandbox();
    try {
      await execWithTransientRetry(id, 'true');
      // dash has no function named ":", so the bomb has a letter for a name.
      const bomb = exec(id, 'exec 2>/dev/null; b(){ b|b& }; b; sleep 6; echo after', { timeoutMs: 30_000 });

      // The bomb can end by itself when its forks fail, so the first samples
      // come early.
      let most = 0;
      for (let sample = 0; sample < 12; sample++) {
        await sleep(200);
        expect((await request.get('/healthz')).status(), 'the service must answer during the bomb').toBe(200);
        if (HAS_COMPOSE) most = Math.max(most, serviceProcesses().length - baseline);
      }
      await bomb;

      if (HAS_COMPOSE) {
        expect(most, 'expected the bomb to make processes').toBeGreaterThan(10);
        // The daemon and the command count too, so a small margin.
        expect(most, 'expected the bomb to stay at the process limit').toBeLessThanOrEqual(processLimit + 8);
      }
      // Another sandbox still starts while this one is at its limit.
      const other = await createSandbox();
      try {
        expect(await execWithTransientRetry(other, 'echo fine')).toHaveSucceeded();
      } finally {
        await deleteSandbox(other);
      }
    } finally {
      await deleteSandbox(id);
    }
    if (HAS_COMPOSE) {
      await expect
        .poll(() => serviceProcesses().length, { timeout: 10_000, message: 'the delete must kill the bomb' })
        .toBeLessThanOrEqual(baseline);
    }
  });

  test('6.17 a sandbox with a directory it made unreadable is deleted', async ({ request }) => {
    const id = await createSandbox();
    const locked = await execWithTransientRetry(id, 'mkdir -p "$HOME/locked/inside" && chmod 000 "$HOME/locked"');
    expect(locked).toHaveSucceeded();

    const deleted = await apiRequest(request, 'DELETE', `/sandboxes/${id}`);
    expect(deleted.status).toBe(204);
    if (HAS_COMPOSE) {
      expect(serviceShell(`test -e ${sandboxDir(id)} && echo present || echo gone`).trim()).toBe('gone');
    }
  });
});

test.describe('Processes of a sandbox', () => {
  // Known failure, a defect of the service: a process whose parent ended
  // cannot start a program. Each execve fails with EFAULT ("Bad address"), so
  // a background job stops working when the command that started it returns.
  // Remove test.fail() when the service is fixed.
  test('a background process starts programs after its command returned', async () => {
    test.fail(true, 'service defect: execve fails with EFAULT in a process whose parent ended');
    const id = await createSandbox();
    try {
      const started = await execWithTransientRetry(
        id,
        '(sleep 2; ls /usr > "$HOME/late.txt" 2>&1; echo "status=$?" >> "$HOME/late.txt") >/dev/null 2>&1 & echo started',
      );
      expect(started).toHaveSucceeded();
      await sleep(4_000);
      expect(await downloadFile(id, '/home/user/late.txt')).toContain('status=0');
    } finally {
      await deleteSandbox(id);
    }
  });

  test('7.1 a delete kills the processes that left the process group of the daemon', async () => {
    test.skip(!HAS_COMPOSE, NEEDS_COMPOSE);
    const withNohup = uniqueSleep();
    const withSetsid = uniqueSleep();
    const id = await createSandbox();
    try {
      // `sleep 1` keeps the shell until both programs started.
      const started = await execWithTransientRetry(
        id,
        `nohup ${withNohup} >/dev/null 2>&1 & setsid ${withSetsid} >/dev/null 2>&1 & sleep 1; echo started`,
      );
      expect(started).toHaveSucceeded();
      expect(processesWith(withNohup)).toHaveLength(1);
      expect(processesWith(withSetsid)).toHaveLength(1);
    } finally {
      await deleteSandbox(id);
    }
    await expect
      .poll(() => [...processesWith(withNohup), ...processesWith(withSetsid)], { timeout: 5_000 })
      .toEqual([]);
    expect(daemonOf(id)).toBeUndefined();
  });

  // 7.2 is the exec of every other test: a request works only if the runner
  // accepts the process that listens on the socket as the daemon it started.

  test('7.3 a daemon that is killed is reported one time, then the sandbox works again', async () => {
    test.skip(!HAS_COMPOSE, NEEDS_COMPOSE);
    const id = await createSandbox();
    try {
      await uploadFile(id, '/home/user/kept.txt', 'kept over the crash');
      await execWithTransientRetry(id, 'true');
      const daemon = daemonOf(id);
      expect(daemon, 'expected to find the daemon').toBeDefined();
      serviceShell(`kill -9 ${daemon!.pid}`);
      await sleep(1_000);

      const reported = await postExec(id, 'echo first');
      expect(reported.status).toBe(409);
      expect(await reported.json()).toMatchObject({ reason: 'sandbox_restarted' });

      const next = await postExec(id, 'cat "$HOME/kept.txt"');
      expect(next.status).toBe(200);
      expect(await next.text()).toContain('kept over the crash');
      expect(daemonOf(id)?.pid, 'expected a new daemon').not.toBe(daemon!.pid);
    } finally {
      await deleteSandbox(id);
    }
  });

  test('7.7 a delete does not wait for a process that holds the output of a command', async ({ request }) => {
    const holder = uniqueSleep();
    const id = await createSandbox();
    await execWithTransientRetry(id, 'true');
    // The background process keeps the output pipe of the command open.
    await startAndDisconnect(id, `${holder} & sleep 1; echo started`);
    await sleep(2_000);
    if (HAS_COMPOSE) expect(processesWith(holder)).toHaveLength(1);

    const started = Date.now();
    const deleted = await apiRequest(request, 'DELETE', `/sandboxes/${id}`);
    expect(deleted.status).toBe(204);
    expect(Date.now() - started, 'the delete took too long').toBeLessThan(10_000);
    if (HAS_COMPOSE) {
      await expect.poll(() => processesWith(holder), { timeout: 5_000 }).toEqual([]);
    }
  });
});
