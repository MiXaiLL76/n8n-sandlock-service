import { test, expect } from '@playwright/test';
import { randomUUID } from 'node:crypto';
import './matchers';
import {
  client,
  createSandbox,
  deleteSandbox,
  exec,
  execWithTransientRetry,
  uploadFile,
  downloadFile,
  apiRequest,
  getApiKey,
  ADMIN_API_KEY,
  ensureTenantAuth,
  adminClient,
  expectParallelCreatesStopAtQuota,
  realHome,
} from './helpers';
import { SandboxServiceError } from '@n8n/sandbox-client';

// A sandbox cannot write /tmp. The file tests use this directory, which the
// service maps to a directory in the real home of the sandbox.
const FILES_DIR = '/home/user/t';

test.describe('Auth', () => {
  test('rejects missing API key', async ({ request }) => {
    const resp = await request.post('/sandboxes', {
      headers: { 'Content-Type': 'application/json' },
      data: {},
    });
    expect(resp.status()).toBe(401);
  });

  test('rejects wrong API key', async ({ request }) => {
    const resp = await request.post('/sandboxes', {
      headers: { 'X-Api-Key': 'wrong-key', 'Content-Type': 'application/json' },
      data: {},
    });
    expect(resp.status()).toBe(401);
  });
});

test.describe('Sandbox lifecycle', () => {
  test('creates and reuses a client-supplied sandbox ID', async ({ request }) => {
    const id = randomUUID();
    const key = await getApiKey();
    try {
      const initialResponses = await Promise.all(
        Array.from({ length: 2 }, () =>
          request.post('/sandboxes', {
            headers: { 'X-Api-Key': key, 'Content-Type': 'application/json' },
            data: { id },
          }),
        ),
      );
      expect(initialResponses.map((response) => response.status()).sort()).toEqual([200, 201]);
      for (const response of initialResponses) {
        expect((await response.json()).id).toBe(id);
      }

      const reused = await request.post('/sandboxes', {
        headers: { 'X-Api-Key': key, 'Content-Type': 'application/json' },
        data: { id },
      });
      expect(reused.status()).toBe(200);
      expect((await reused.json()).id).toBe(id);
    } finally {
      await deleteSandbox(id);
    }
  });

  test('rejects invalid client-supplied sandbox IDs', async ({ request }) => {
    const key = await getApiKey();
    for (const id of ['', 'not-a-uuid', randomUUID().toUpperCase()]) {
      const response = await request.post('/sandboxes', {
        headers: { 'X-Api-Key': key, 'Content-Type': 'application/json' },
        data: { id },
      });
      expect(response.status()).toBe(400);
    }
  });

  test('rejects trailing data in a create request', async ({ request }) => {
    const id = randomUUID();
    const response = await request.post('/sandboxes', {
      headers: { 'X-Api-Key': await getApiKey(), 'Content-Type': 'application/json' },
      data: `{"id":"${id}"} {}`,
    });
    expect(response.status()).toBe(400);

    const sandbox = await apiRequest(request, 'GET', `/sandboxes/${id}`);
    expect(sandbox.status).toBe(404);
  });

  test('create, exec, delete', async ({ request }) => {
    const id = await createSandbox();
    expect(id).toBeTruthy();

    const result = await exec(id, 'echo hello world');
    expect(result.stdout).toBe('hello world\n');
    expect(result).toHaveSucceeded();

    await deleteSandbox(id);

    // GET after delete should be 404
    const resp = await apiRequest(request, 'GET', `/sandboxes/${id}`);
    expect(resp.status).toBe(404);
  });

  test('get non-existent sandbox returns 404', async ({ request }) => {
    const resp = await apiRequest(request, 'GET', '/sandboxes/00000000-0000-0000-0000-000000000000');
    expect(resp.status).toBe(404);
  });

  test('invalid sandbox ID returns 400', async ({ request }) => {
    const resp = await apiRequest(request, 'GET', '/sandboxes/not-a-uuid');
    expect(resp.status).toBe(400);
  });

  test('delete of missing sandbox returns 404', async ({ request }) => {
    const id = await createSandbox();
    const resp1 = await apiRequest(request, 'DELETE', `/sandboxes/${id}`);
    expect(resp1.status).toBe(204);
    const resp2 = await apiRequest(request, 'DELETE', `/sandboxes/${id}`);
    expect(resp2.status).toBe(404);
  });
});

test.describe('Exec', () => {
  let sandboxId: string;

  test.beforeEach(async () => {
    sandboxId = await createSandbox();
    await execWithTransientRetry(sandboxId, 'true', { timeoutMs: 5_000, retryWindowMs: 12_000 });
  });

  test.afterEach(async () => {
    await deleteSandbox(sandboxId);
  });

  test('simple echo', async () => {
    const result = await exec(sandboxId, 'echo hello');
    expect(result.stdout).toBe('hello\n');
    expect(result).toHaveSucceeded();
  });

  test('command with args', async () => {
    const result = await exec(sandboxId, 'ls -la /usr');
    expect(result).toHaveSucceeded();
  });

  test('stderr output', async () => {
    const result = await exec(sandboxId, 'echo error >&2');
    expect(result.stderr).toContain('error');
    expect(result).toHaveSucceeded();
  });

  test('non-zero exit code', async () => {
    const result = await execWithTransientRetry(sandboxId, 'exit 42', {
      timeoutMs: 10_000,
      retryWindowMs: 12_000,
    });
    expect(result.exitCode).toBe(42);
    expect(result.success).toBe(false);
  });

  test('killed command process returns structured exec failure', async () => {
    const result = await exec(
      sandboxId,
      `python3 -c "import os, signal; os.kill(os.getpid(), signal.SIGKILL)"`,
    );
    expect(result.success).toBe(false);
    expect(result.exitCode).not.toBe(0);
    expect(result.timedOut).toBe(false);
  });

  // PID 1 is the init of the container of the service, not a process of the
  // sandbox, so the signal is refused. What a daemon that ends does is covered
  // in isolation.spec.ts.
  test('SIGKILL at PID 1 is refused and leaves the sandbox usable', async () => {
    const killed = await exec(sandboxId, 'kill -9 1');
    expect(killed.exitCode).not.toBe(0);
    expect(killed.stderr).toMatch(/not permitted|No such process/);

    const after = await exec(sandboxId, 'echo still-here');
    expect(after).toHaveSucceeded();
    expect(after.stdout).toBe('still-here\n');
  });

  // The init of the container (tini) reaps orphans.
  test('orphaned processes leave no zombie', async () => {
    // The third field of /proc/<pid>/stat is the process state; Z is a zombie.
    const expectNoZombie = async () => {
      const states = await exec(
        sandboxId,
        `cat /proc/[0-9]*/stat 2>/dev/null | cut -d' ' -f3 | tr -d '\\n'`,
      );
      expect(states).toHaveSucceeded();
      expect(states.stdout.trim()).not.toBe('');
      expect(states.stdout).not.toContain('Z');
    };

    // A background child that outlives its command.
    const started = await exec(sandboxId, '(sleep 1 &); echo started');
    expect(started.stdout).toBe('started\n');
    await new Promise((resolve) => setTimeout(resolve, 2_000));
    await expectNoZombie();

    // The children of a command that is killed at its timeout.
    const timedOut = await exec(sandboxId, 'sleep 60 & sleep 60 & wait', { timeoutMs: 1_000 });
    expect(timedOut.timedOut).toBe(true);
    await new Promise((resolve) => setTimeout(resolve, 1_000));
    await expectNoZombie();
  });

  test('environment variables as map', async () => {
    const result = await exec(sandboxId, 'echo $MY_VAR', {
      env: { MY_VAR: 'sandbox_test' },
    });
    expect(result.stdout).toBe('sandbox_test\n');
  });

  test('environment variables as array returns 400', async ({ request }) => {
    const resp = await apiRequest(request, 'POST', `/sandboxes/${sandboxId}/executions`, {
      data: { command: 'echo $FOO', env: ['FOO=bar'] },
    });
    expect(resp.status).toBe(400);
  });

  test('working directory', async () => {
    const result = await exec(sandboxId, 'pwd', { workdir: '/usr/lib' });
    expect(result.stdout.trim()).toBe('/usr/lib');
  });

  // /home/user in a request is the real home of the sandbox, and the output
  // of a command shows the real path.
  test('working directory below /home/user is the real home', async () => {
    const result = await exec(sandboxId, 'pwd', { workdir: '/home/user/workspace' });
    expect(result).toHaveSucceeded();
    expect(result.stdout.trim()).toBe(`${realHome(sandboxId)}/workspace`);
  });

  test('~, $HOME and /home/user name the same directory', async () => {
    const result = await exec(sandboxId, 'echo ~; echo $HOME; cd /home/user && pwd');
    expect(result).toHaveSucceeded();
    const home = realHome(sandboxId);
    expect(result.stdout.trim().split('\n')).toEqual([home, home, home]);
  });

  test('pipe commands via shell', async () => {
    const result = await execWithTransientRetry(sandboxId, 'echo hello | tr a-z A-Z', {
      timeoutMs: 10_000,
      retryWindowMs: 12_000,
    });
    expect(result.stdout).toBe('HELLO\n');
  });

  test('tilde expands in shell command', async () => {
    const result = await execWithTransientRetry(sandboxId, 'echo ~/', {
      timeoutMs: 10_000,
      retryWindowMs: 12_000,
    });
    expect(result.stdout.trim()).toBe(`${realHome(sandboxId)}/`);
    expect(result).toHaveSucceeded();
  });

  test('missing command returns 400', async ({ request }) => {
    const resp = await apiRequest(request, 'POST', `/sandboxes/${sandboxId}/executions`, {
      data: {},
    });
    expect(resp.status).toBe(400);
  });

  test('timeout kills long-running command', async () => {
    const start = Date.now();
    const result = await exec(sandboxId, 'sleep 30', { timeoutMs: 5000 });
    const elapsed = Date.now() - start;

    expect(elapsed).toBeLessThan(10_000);
    expect(result.timedOut).toBe(true);
    expect(result.killed).toBe(true);
  });

  test('executionTimeMs is always present', async () => {
    const result = await exec(sandboxId, 'true');
    expect(result).toHaveProperty('executionTimeMs');
    expect(typeof result.executionTimeMs).toBe('number');
  });

  test('exitCode is present even when 0', async () => {
    const result = await exec(sandboxId, 'true');
    expect(result).toHaveProperty('exitCode');
    expect(result).toHaveSucceeded();
  });

  test('sandbox runs as non-root user', async () => {
    const result = await exec(sandboxId, 'id -u');
    expect(result.stdout.trim()).not.toBe('0');
  });

  test('exec on deleted sandbox returns 404', async ({ request }) => {
    const tempId = await createSandbox();
    await deleteSandbox(tempId);
    const resp = await apiRequest(request, 'POST', `/sandboxes/${tempId}/executions`, {
      data: { command: 'echo hi' },
    });
    expect(resp.status).toBe(404);
  });
});

test.describe('File operations', () => {
  let sandboxId: string;

  test.beforeEach(async () => {
    sandboxId = await createSandbox();
    await execWithTransientRetry(sandboxId, `mkdir -p ${FILES_DIR}`, { timeoutMs: 5_000, retryWindowMs: 12_000 });
  });

  test.afterEach(async () => {
    await deleteSandbox(sandboxId);
  });

  test('upload and download returns raw content (not base64)', async () => {
    const content = 'hello from upload test';
    await uploadFile(sandboxId, 'home/user/t/test.txt', content);
    const downloaded = await downloadFile(sandboxId, 'home/user/t/test.txt');
    expect(downloaded).toBe(content);
  });

  test('file append', async ({ request }) => {
    await uploadFile(sandboxId, 'home/user/t/append.txt', 'first');
    const resp = await request.post(`/sandboxes/${sandboxId}/files?path=${encodeURIComponent('/home/user/t/append.txt')}`, {
      headers: { 'X-Api-Key': await getApiKey(), 'Content-Type': 'application/octet-stream' },
      data: '-second',
    });
    expect(resp.status()).toBe(200);
    const downloaded = await downloadFile(sandboxId, 'home/user/t/append.txt');
    expect(downloaded).toBe('first-second');
  });

  test('overwrite=false returns 409', async ({ request }) => {
    await uploadFile(sandboxId, 'home/user/t/nowrite.txt', 'original');
    const resp = await request.put(
      `/sandboxes/${sandboxId}/files?path=${encodeURIComponent('/home/user/t/nowrite.txt')}&overwrite=false`,
      {
        headers: { 'X-Api-Key': await getApiKey(), 'Content-Type': 'application/octet-stream' },
        data: 'overwrite attempt',
      },
    );
    expect(resp.status()).toBe(409);
  });

  // Known failure, a defect of the service: the SDK unpacks the archive of
  // writeFiles at "/", which a sandbox cannot open, so the request gets 500.
  // The names in the archive start with home/user, which nothing maps to the
  // real home. Remove test.fail() when the service is fixed.
  test('writeFiles writes 150 files in one request', async () => {
    test.fail(true, 'service defect: files/archive with path=/ gets 500, so the writeFiles of the SDK fails');
    const root = '/home/user/archive';
    // Past the 100 bytes a ustar header holds, so the SDK sends a pax header.
    const longPath = `${root}/${'long-directory-name/'.repeat(6)}file.txt`;
    const files = Array.from({ length: 149 }, (_, i) => ({
      path: `${root}/dir-${i % 10}/sub/file-${i}.txt`,
      content: `content ${i}\n`,
    }));
    files.push({ path: longPath, content: 'long' });

    await client.writeFiles(sandboxId, files);

    const count = await exec(sandboxId, `find ${root} -type f | wc -l`);
    expect(count).toHaveSucceeded();
    expect(count.stdout.trim()).toBe('150');
    expect(await downloadFile(sandboxId, `${root}/dir-3/sub/file-13.txt`)).toBe('content 13\n');
    expect(await downloadFile(sandboxId, longPath)).toBe('long');

    await client.writeFiles(sandboxId, [{ path: `${root}/dir-3/sub/file-13.txt`, content: 'overwritten' }]);
    expect(await downloadFile(sandboxId, `${root}/dir-3/sub/file-13.txt`)).toBe('overwritten');
  });

  test('an archive that is not a tar is refused', async ({ request }) => {
    const invalid = await apiRequest(request, 'POST', `/sandboxes/${sandboxId}/files/archive?path=/home/user/t`, {
      data: 'not an archive',
      rawHeaders: { 'X-Api-Key': await getApiKey(), 'Content-Type': 'application/x-tar' },
    });
    expect(invalid.status).toBe(400);
    expect(invalid.body).toContain('invalid archive');
  });

  test('stat file', async () => {
    await uploadFile(sandboxId, 'home/user/t/stat.txt', 'content');
    const stat = await client.stat(sandboxId, '/home/user/t/stat.txt');
    expect(stat.name).toBe('stat.txt');
    expect(stat.type).toBe('file');
    expect(stat.size).toBe(7);
  });

  test('list files', async () => {
    await uploadFile(sandboxId, 'home/user/t/list-a.txt', 'a');
    await uploadFile(sandboxId, 'home/user/t/list-b.py', 'b');
    await uploadFile(sandboxId, 'home/user/t/list-c.txt', 'c');

    const files = await client.listFiles(sandboxId, { path: '/home/user/t', extension: '.txt' });
    const names = files.map((f) => f.name);
    expect(names).toContain('list-a.txt');
    expect(names).toContain('list-c.txt');
    expect(names).not.toContain('list-b.py');
  });

  test('recursive list', async () => {
    await client.mkdir(sandboxId, '/home/user/t/sub', true);
    await uploadFile(sandboxId, 'home/user/t/top.txt', 'top');
    await uploadFile(sandboxId, 'home/user/t/sub/nested.txt', 'nested');

    const files = await client.listFiles(sandboxId, { path: '/home/user/t', recursive: true });
    const names = files.map((f) => f.name);
    expect(names).toContain('sub/nested.txt');
  });

  test('mkdir', async ({ request }) => {
    const resp = await apiRequest(
      request,
      'POST',
      `/sandboxes/${sandboxId}/mkdir?path=${encodeURIComponent('/home/user/t/newdir')}&recursive=true`,
    );
    expect(resp.status).toBe(201);
  });

  test('copy file', async () => {
    await uploadFile(sandboxId, 'home/user/t/original.txt', 'copy me');
    await client.copyFile(sandboxId, { src: '/home/user/t/original.txt', dest: '/home/user/t/copied.txt' });
    const downloaded = await downloadFile(sandboxId, 'home/user/t/copied.txt');
    expect(downloaded).toBe('copy me');
  });

  test('move file', async () => {
    await uploadFile(sandboxId, 'home/user/t/before.txt', 'move me');
    await client.moveFile(sandboxId, { src: '/home/user/t/before.txt', dest: '/home/user/t/after.txt' });

    const downloaded = await downloadFile(sandboxId, 'home/user/t/after.txt');
    expect(downloaded).toBe('move me');

    const error = await client.stat(sandboxId, '/home/user/t/before.txt').catch((e) => e);
    expect(error).toBeInstanceOf(SandboxServiceError);
    expect((error as SandboxServiceError).status).toBe(404);
  });

  test('delete file', async () => {
    await uploadFile(sandboxId, 'home/user/t/todelete.txt', 'bye');
    await client.deleteFile(sandboxId, '/home/user/t/todelete.txt');

    const error = await client.stat(sandboxId, '/home/user/t/todelete.txt').catch((e) => e);
    expect(error).toBeInstanceOf(SandboxServiceError);
    expect((error as SandboxServiceError).status).toBe(404);
  });

  test('delete with force on non-existent', async ({ request }) => {
    const resp = await apiRequest(
      request,
      'DELETE',
      `/sandboxes/${sandboxId}/files?path=${encodeURIComponent('/home/user/t/nonexistent')}&force=true`,
    );
    expect(resp.status).toBe(204);
  });

  test('delete non-empty dir without recursive returns 400', async ({ request }) => {
    await client.mkdir(sandboxId, '/home/user/t/notempty', true);
    await uploadFile(sandboxId, 'home/user/t/notempty/file.txt', 'content');
    const resp = await apiRequest(
      request,
      'DELETE',
      `/sandboxes/${sandboxId}/files?path=${encodeURIComponent('/home/user/t/notempty')}`,
    );
    expect(resp.status).toBe(400);
  });

  test('delete non-empty dir with recursive succeeds', async ({ request }) => {
    await client.mkdir(sandboxId, '/home/user/t/rmdir', true);
    await uploadFile(sandboxId, 'home/user/t/rmdir/file.txt', 'content');
    const resp = await apiRequest(
      request,
      'DELETE',
      `/sandboxes/${sandboxId}/files?path=${encodeURIComponent('/home/user/t/rmdir')}&recursive=true`,
    );
    expect(resp.status).toBe(204);
  });

  // Known failure, a defect of the service: the error of a file request below
  // /home/user names the real home, where a stat of the same file answers
  // with the path of the request. Remove test.fail() when the service is fixed.
  test('error messages name the path of the request, not the real home', async ({ request }) => {
    test.fail(true, 'service defect: file API errors show the real home path');
    const resp = await apiRequest(
      request,
      'GET',
      `/sandboxes/${sandboxId}/files/content?path=${encodeURIComponent('/home/user/nonexistent.txt')}`,
    );
    expect(resp.status).toBe(404);
    expect(resp.body).not.toContain(realHome(sandboxId));
  });

  test('error messages do not leak internal paths', async ({ request }) => {
    const resp = await apiRequest(
      request,
      'GET',
      `/sandboxes/${sandboxId}/files/content?path=${encodeURIComponent('/nonexistent/file.txt')}`,
    );
    expect(resp.status).toBe(404);
    expect(resp.body).not.toContain('/sandbox/');
    expect(resp.body).not.toContain('/var/sandboxes/');
  });

  // --- Upload (PUT /sandboxes/{id}/files?path=...) ---

  test('upload missing path returns 400', async ({ request }) => {
    const resp = await request.put(`/sandboxes/${sandboxId}/files`, {
      headers: { 'X-Api-Key': await getApiKey(), 'Content-Type': 'application/octet-stream' },
      data: 'content',
    });
    expect(resp.status()).toBe(400);
  });

  test('upload creates intermediate directories', async () => {
    await uploadFile(sandboxId, '/home/user/t/a/b/c/deep.txt', 'deep content');
    const downloaded = await downloadFile(sandboxId, '/home/user/t/a/b/c/deep.txt');
    expect(downloaded).toBe('deep content');
  });

  test('upload overwrites existing file by default', async () => {
    await uploadFile(sandboxId, '/home/user/t/overwrite.txt', 'original');
    await uploadFile(sandboxId, '/home/user/t/overwrite.txt', 'replaced');
    const downloaded = await downloadFile(sandboxId, '/home/user/t/overwrite.txt');
    expect(downloaded).toBe('replaced');
  });

  test('upload empty file', async () => {
    await uploadFile(sandboxId, '/home/user/t/empty.txt', '');
    const downloaded = await downloadFile(sandboxId, '/home/user/t/empty.txt');
    expect(downloaded).toBe('');
  });

  test('upload binary content', async ({ request }) => {
    const buf = Buffer.from([0x00, 0x01, 0x02, 0xff, 0xfe, 0xfd]);
    await uploadFile(sandboxId, '/home/user/t/binary.bin', buf);
    const resp = await request.get(
      `/sandboxes/${sandboxId}/files/content?path=${encodeURIComponent('/home/user/t/binary.bin')}`,
      { headers: { 'X-Api-Key': await getApiKey() } },
    );
    expect(resp.status()).toBe(200);
    const body = await resp.body();
    expect(Buffer.compare(body, buf)).toBe(0);
  });

  test('upload path with spaces', async () => {
    await uploadFile(sandboxId, '/home/user/t/my folder/my file.txt', 'spaces work');
    const downloaded = await downloadFile(sandboxId, '/home/user/t/my folder/my file.txt');
    expect(downloaded).toBe('spaces work');
  });

  test('upload path with special characters', async () => {
    await uploadFile(sandboxId, '/home/user/t/special (1)/file [2].txt', 'special chars');
    const downloaded = await downloadFile(sandboxId, '/home/user/t/special (1)/file [2].txt');
    expect(downloaded).toBe('special chars');
  });

  // --- Download (GET /sandboxes/{id}/files/content?path=...) ---

  test('download missing path returns 400', async ({ request }) => {
    const resp = await apiRequest(request, 'GET', `/sandboxes/${sandboxId}/files/content`);
    expect(resp.status).toBe(400);
  });

  test('download non-existent file returns 404', async ({ request }) => {
    const resp = await apiRequest(
      request,
      'GET',
      `/sandboxes/${sandboxId}/files/content?path=${encodeURIComponent('/home/user/t/nope.txt')}`,
    );
    expect(resp.status).toBe(404);
  });

  // --- Append (POST /sandboxes/{id}/files?path=...) ---

  test('append missing path returns 400', async ({ request }) => {
    const resp = await request.post(`/sandboxes/${sandboxId}/files`, {
      headers: { 'X-Api-Key': await getApiKey(), 'Content-Type': 'application/octet-stream' },
      data: 'data',
    });
    expect(resp.status()).toBe(400);
  });

  test('append creates file if it does not exist', async ({ request }) => {
    const resp = await request.post(
      `/sandboxes/${sandboxId}/files?path=${encodeURIComponent('/home/user/t/append-new.txt')}`,
      {
        headers: { 'X-Api-Key': await getApiKey(), 'Content-Type': 'application/octet-stream' },
        data: 'created by append',
      },
    );
    expect(resp.status()).toBe(200);
    const downloaded = await downloadFile(sandboxId, '/home/user/t/append-new.txt');
    expect(downloaded).toBe('created by append');
  });

  test('append with spaces in path', async ({ request }) => {
    await uploadFile(sandboxId, '/home/user/t/append dir/log file.txt', 'line1');
    const resp = await request.post(
      `/sandboxes/${sandboxId}/files?path=${encodeURIComponent('/home/user/t/append dir/log file.txt')}`,
      {
        headers: { 'X-Api-Key': await getApiKey(), 'Content-Type': 'application/octet-stream' },
        data: '-line2',
      },
    );
    expect(resp.status()).toBe(200);
    const downloaded = await downloadFile(sandboxId, '/home/user/t/append dir/log file.txt');
    expect(downloaded).toBe('line1-line2');
  });

  // --- Delete (DELETE /sandboxes/{id}/files?path=...) ---

  test('delete missing path returns 400', async ({ request }) => {
    const resp = await apiRequest(request, 'DELETE', `/sandboxes/${sandboxId}/files`);
    expect(resp.status).toBe(400);
  });

  test('delete non-existent file without force returns error', async ({ request }) => {
    const resp = await apiRequest(
      request,
      'DELETE',
      `/sandboxes/${sandboxId}/files?path=${encodeURIComponent('/home/user/t/does-not-exist.txt')}`,
    );
    expect(resp.status).toBe(404);
  });

  test('delete file with spaces in path', async ({ request }) => {
    await uploadFile(sandboxId, '/home/user/t/to delete/file name.txt', 'bye');
    const resp = await apiRequest(
      request,
      'DELETE',
      `/sandboxes/${sandboxId}/files?path=${encodeURIComponent('/home/user/t/to delete/file name.txt')}`,
    );
    expect(resp.status).toBe(204);

    const statResp = await apiRequest(
      request,
      'GET',
      `/sandboxes/${sandboxId}/stat?path=${encodeURIComponent('/home/user/t/to delete/file name.txt')}`,
    );
    expect(statResp.status).toBe(404);
  });

  // --- Stat (GET /sandboxes/{id}/stat?path=...) ---

  test('stat missing path returns 400', async ({ request }) => {
    const resp = await apiRequest(request, 'GET', `/sandboxes/${sandboxId}/stat`);
    expect(resp.status).toBe(400);
  });

  test('stat non-existent file returns 404', async ({ request }) => {
    const resp = await apiRequest(
      request,
      'GET',
      `/sandboxes/${sandboxId}/stat?path=${encodeURIComponent('/home/user/t/nope.txt')}`,
    );
    expect(resp.status).toBe(404);
  });

  test('stat directory', async () => {
    await client.mkdir(sandboxId, '/home/user/t/statdir', true);
    const stat = await client.stat(sandboxId, '/home/user/t/statdir');
    expect(stat.type).toBe('directory');
  });

  test('stat file with spaces in path', async () => {
    await uploadFile(sandboxId, '/home/user/t/stat dir/stat file.txt', 'hello');
    const stat = await client.stat(sandboxId, '/home/user/t/stat dir/stat file.txt');
    expect(stat.name).toBe('stat file.txt');
    expect(stat.type).toBe('file');
    expect(stat.size).toBe(5);
  });

  // --- List (GET /sandboxes/{id}/files?path=...) ---

  // Known failure, a defect of the service: docs/API.md gives "/" as the
  // default path, but a sandbox cannot read "/", so the request gets 500.
  // Remove test.fail() when the service is fixed.
  test('list defaults to root when path omitted', async () => {
    test.fail(true, 'service defect: a file list with no path gets 500');
    const files = await client.listFiles(sandboxId);
    expect(Array.isArray(files)).toBe(true);
  });

  test('a path the sandbox cannot write is refused', async ({ request }) => {
    const resp = await request.put(`/sandboxes/${sandboxId}/files?path=${encodeURIComponent('/tmp/outside.txt')}`, {
      headers: { 'X-Api-Key': await getApiKey(), 'Content-Type': 'application/octet-stream' },
      data: 'content',
    });
    expect(resp.status()).toBeGreaterThanOrEqual(400);
    expect(await resp.text()).toContain('permission denied');
  });

  test('list non-existent directory returns 404', async ({ request }) => {
    const resp = await apiRequest(
      request,
      'GET',
      `/sandboxes/${sandboxId}/files?path=${encodeURIComponent('/home/user/t/no-such-dir')}`,
    );
    expect(resp.status).toBe(404);
  });

  test('list directory with spaces in path', async () => {
    await uploadFile(sandboxId, '/home/user/t/list dir/a.txt', 'a');
    await uploadFile(sandboxId, '/home/user/t/list dir/b.txt', 'b');
    const files = await client.listFiles(sandboxId, { path: '/home/user/t/list dir' });
    const names = files.map((f) => f.name);
    expect(names).toContain('a.txt');
    expect(names).toContain('b.txt');
  });

  // --- Mkdir (POST /sandboxes/{id}/mkdir?path=...) ---

  test('mkdir missing path returns 400', async ({ request }) => {
    const resp = await apiRequest(request, 'POST', `/sandboxes/${sandboxId}/mkdir`);
    expect(resp.status).toBe(400);
  });

  test('mkdir without recursive fails when parent missing', async ({ request }) => {
    const resp = await apiRequest(
      request,
      'POST',
      `/sandboxes/${sandboxId}/mkdir?path=${encodeURIComponent('/home/user/t/no-parent/child')}`,
    );
    expect(resp.status).not.toBe(201);
  });

  test('mkdir with spaces in path', async () => {
    await client.mkdir(sandboxId, '/home/user/t/my new dir/sub dir', true);
    const stat = await client.stat(sandboxId, '/home/user/t/my new dir/sub dir');
    expect(stat.type).toBe('directory');
  });

  // --- Copy (POST /sandboxes/{id}/files/copy) ---

  test('copy missing src/dest returns 400', async ({ request }) => {
    const resp = await apiRequest(request, 'POST', `/sandboxes/${sandboxId}/files/copy`, {
      data: { src: '/home/user/t/foo.txt' },
    });
    expect(resp.status).toBe(400);
  });

  test('copy non-existent source returns 404', async ({ request }) => {
    const resp = await apiRequest(request, 'POST', `/sandboxes/${sandboxId}/files/copy`, {
      data: { src: '/home/user/t/nope.txt', dest: '/home/user/t/dest.txt' },
    });
    expect(resp.status).toBe(404);
  });

  test('copy overwrite=false on existing dest returns 409', async ({ request }) => {
    await uploadFile(sandboxId, '/home/user/t/copy-src.txt', 'src');
    await uploadFile(sandboxId, '/home/user/t/copy-dest.txt', 'dest');
    const resp = await apiRequest(request, 'POST', `/sandboxes/${sandboxId}/files/copy`, {
      data: { src: '/home/user/t/copy-src.txt', dest: '/home/user/t/copy-dest.txt', overwrite: false },
    });
    expect(resp.status).toBe(409);
  });

  test('copy directory with recursive', async () => {
    await uploadFile(sandboxId, '/home/user/t/cpdir/a.txt', 'a');
    await uploadFile(sandboxId, '/home/user/t/cpdir/b.txt', 'b');
    await client.copyFile(sandboxId, { src: '/home/user/t/cpdir', dest: '/home/user/t/cpdir-copy', recursive: true });
    const a = await downloadFile(sandboxId, '/home/user/t/cpdir-copy/a.txt');
    expect(a).toBe('a');
    const b = await downloadFile(sandboxId, '/home/user/t/cpdir-copy/b.txt');
    expect(b).toBe('b');
  });

  test('copy directory without recursive returns 400', async ({ request }) => {
    await uploadFile(sandboxId, '/home/user/t/cpdir2/a.txt', 'a');
    const resp = await apiRequest(request, 'POST', `/sandboxes/${sandboxId}/files/copy`, {
      data: { src: '/home/user/t/cpdir2', dest: '/home/user/t/cpdir2-copy' },
    });
    expect(resp.status).toBe(400);
  });

  test('copy file with spaces in path', async () => {
    await uploadFile(sandboxId, '/home/user/t/copy src/my file.txt', 'spaced');
    await client.copyFile(sandboxId, { src: '/home/user/t/copy src/my file.txt', dest: '/home/user/t/copy dest/my file.txt' });
    const downloaded = await downloadFile(sandboxId, '/home/user/t/copy dest/my file.txt');
    expect(downloaded).toBe('spaced');
  });

  // --- Move (POST /sandboxes/{id}/files/move) ---

  test('move missing src/dest returns 400', async ({ request }) => {
    const resp = await apiRequest(request, 'POST', `/sandboxes/${sandboxId}/files/move`, {
      data: { src: '/home/user/t/foo.txt' },
    });
    expect(resp.status).toBe(400);
  });

  test('move non-existent source returns 404', async ({ request }) => {
    const resp = await apiRequest(request, 'POST', `/sandboxes/${sandboxId}/files/move`, {
      data: { src: '/home/user/t/nope.txt', dest: '/home/user/t/dest.txt' },
    });
    expect(resp.status).toBe(404);
  });

  test('move overwrite=false on existing dest returns 409', async ({ request }) => {
    await uploadFile(sandboxId, '/home/user/t/mv-src.txt', 'src');
    await uploadFile(sandboxId, '/home/user/t/mv-dest.txt', 'dest');
    const resp = await apiRequest(request, 'POST', `/sandboxes/${sandboxId}/files/move`, {
      data: { src: '/home/user/t/mv-src.txt', dest: '/home/user/t/mv-dest.txt', overwrite: false },
    });
    expect(resp.status).toBe(409);
  });

  test('move file with spaces in path', async () => {
    await uploadFile(sandboxId, '/home/user/t/move src/old name.txt', 'moving');
    await client.moveFile(sandboxId, { src: '/home/user/t/move src/old name.txt', dest: '/home/user/t/move dest/new name.txt' });
    const downloaded = await downloadFile(sandboxId, '/home/user/t/move dest/new name.txt');
    expect(downloaded).toBe('moving');

    const error = await client.stat(sandboxId, '/home/user/t/move src/old name.txt').catch((e) => e);
    expect(error).toBeInstanceOf(SandboxServiceError);
    expect((error as SandboxServiceError).status).toBe(404);
  });

  // --- File visibility between API and exec ---

  test('file uploaded via API is visible to exec', async () => {
    await uploadFile(sandboxId, '/home/user/t/exec-visible.txt', 'from api');
    const result = await execWithTransientRetry(sandboxId, 'cat /home/user/t/exec-visible.txt', {
      timeoutMs: 10_000,
      retryWindowMs: 12_000,
    });
    expect(result.stdout).toBe('from api\n');
    expect(result).toHaveSucceeded();
  });

  test('file created by exec is downloadable via API', async () => {
    await execWithTransientRetry(sandboxId, 'echo -n "from exec" > /home/user/t/api-visible.txt', {
      timeoutMs: 10_000,
      retryWindowMs: 12_000,
    });
    const downloaded = await downloadFile(sandboxId, '/home/user/t/api-visible.txt');
    expect(downloaded).toBe('from exec');
  });

  test('exec can read file with spaces in path', async () => {
    await uploadFile(sandboxId, '/home/user/t/space dir/space file.txt', 'spaced content');
    const downloaded = await downloadFile(sandboxId, '/home/user/t/space dir/space file.txt');
    expect(downloaded).toBe('spaced content');
    const result = await execWithTransientRetry(sandboxId, "cat '/home/user/t/space dir/space file.txt'", {
      timeoutMs: 10_000,
      retryWindowMs: 12_000,
    });
    expect(result.stdout).toBe('spaced content\n');
    expect(result).toHaveSucceeded();
  });
});

test.describe('Sandbox isolation', () => {
  test('files are isolated between sandboxes', async ({ request }) => {
    const id1 = await createSandbox();
    const id2 = await createSandbox();

    try {
      await uploadFile(id1, 'home/user/t/secret.txt', 'sandbox1 secret');

      const resp = await apiRequest(request, 'GET', `/sandboxes/${id2}/files/content?path=${encodeURIComponent('/home/user/t/secret.txt')}`);
      expect(resp.status).toBe(404);
    } finally {
      await deleteSandbox(id1);
      await deleteSandbox(id2);
    }
  });

  test('concurrent writes to the same path do not leak across sandboxes', async () => {
    const id1 = await createSandbox();
    const id2 = await createSandbox();
    const sharedPath = '/home/user/t/shared-isolation.txt';

    try {
      await Promise.all([
        uploadFile(id1, 'home/user/t/shared-isolation.txt', 'sandbox-one'),
        uploadFile(id2, 'home/user/t/shared-isolation.txt', 'sandbox-two'),
      ]);

      expect(await downloadFile(id1, sharedPath)).toBe('sandbox-one');
      expect(await downloadFile(id2, sharedPath)).toBe('sandbox-two');
    } finally {
      await deleteSandbox(id1);
      await deleteSandbox(id2);
    }
  });
});

test.describe('Deleted Sandbox 404 Tests', () => {
  test('file operations on deleted sandbox return 404', async ({ request }) => {
    const tempId = await createSandbox();
    await deleteSandbox(tempId);

    const endpoints = [
      { method: 'GET', path: `/sandboxes/${tempId}/files` },
      { method: 'GET', path: `/sandboxes/${tempId}/files/content?path=/home/user/t/test.txt` },
      { method: 'PUT', path: `/sandboxes/${tempId}/files`, data: { path: '/home/user/t/test.txt', content: 'test' } },
      { method: 'POST', path: `/sandboxes/${tempId}/files`, data: { path: '/home/user/t/test.txt', content: 'test' } },
      { method: 'POST', path: `/sandboxes/${tempId}/files/archive?path=/home/user/t`, data: 'test' },
      { method: 'DELETE', path: `/sandboxes/${tempId}/files?path=/home/user/t/test.txt` },
      { method: 'POST', path: `/sandboxes/${tempId}/files/copy`, data: { src: '/home/user/t/src.txt', dest: '/home/user/t/dest.txt' } },
      { method: 'POST', path: `/sandboxes/${tempId}/files/move`, data: { src: '/home/user/t/src.txt', dest: '/home/user/t/dest.txt' } },
      { method: 'POST', path: `/sandboxes/${tempId}/mkdir?path=/home/user/t/newdir` },
      { method: 'GET', path: `/sandboxes/${tempId}/stat?path=/home/user/t/test.txt` },
    ];

    for (const endpoint of endpoints) {
      const resp = await apiRequest(request, endpoint.method as any, endpoint.path, endpoint.data ? { data: endpoint.data } : {});
      expect(resp.status, `${endpoint.method} ${endpoint.path} should return 404`).toBe(404);
    }
  });
});

test.describe('Tenant isolation', () => {
  test('tenant cannot access another tenant sandbox', async ({ request }) => {
    await ensureTenantAuth();
    const id = await createSandbox();
    let otherTenantId: string | undefined;

    try {
      const other = await request.post('/admin/tenants', {
        headers: { 'X-Api-Key': ADMIN_API_KEY, 'Content-Type': 'application/json' },
        data: { name: `other-${Date.now()}` },
      });
      expect(other.status()).toBe(201);
      const otherBody = await other.json();
      otherTenantId = otherBody.tenant.id as string;
      const otherKey = otherBody.key.api_key as string;
      const otherHeaders = { 'X-Api-Key': otherKey };

      const getResp = await request.get(`/sandboxes/${id}`, {
        headers: otherHeaders,
      });
      expect(getResp.status()).toBe(404);

      const listResp = await request.get('/sandboxes', {
        headers: otherHeaders,
      });
      expect(listResp.status()).toBe(200);
      expect(await listResp.json()).toEqual([]);

      const deleteResp = await request.delete(`/sandboxes/${id}`, {
        headers: otherHeaders,
      });
      expect(deleteResp.status()).toBe(404);

      const execResp = await request.post(`/sandboxes/${id}/executions`, {
        headers: { ...otherHeaders, 'Content-Type': 'application/json' },
        data: { command: 'echo pwned' },
      });
      expect(execResp.status()).toBe(404);

      const proxyRoutes: Array<{
        method: 'GET' | 'PUT' | 'POST' | 'DELETE';
        path: string;
        data?: string | Record<string, string>;
        contentType?: string;
      }> = [
        { method: 'GET', path: `/sandboxes/${id}/files` },
        { method: 'GET', path: `/sandboxes/${id}/files/content?path=/home/user/t/x` },
        {
          method: 'PUT',
          path: `/sandboxes/${id}/files?path=/home/user/t/x`,
          data: 'pwned',
          contentType: 'application/octet-stream',
        },
        {
          method: 'POST',
          path: `/sandboxes/${id}/files?path=/home/user/t/x`,
          data: 'pwned',
          contentType: 'application/octet-stream',
        },
        { method: 'DELETE', path: `/sandboxes/${id}/files?path=/home/user/t/x` },
        {
          method: 'POST',
          path: `/sandboxes/${id}/files/archive?path=/home/user/t`,
          data: 'pwned',
          contentType: 'application/x-tar',
        },
        {
          method: 'POST',
          path: `/sandboxes/${id}/files/copy`,
          data: { src: '/home/user/t/a', dest: '/home/user/t/b' },
          contentType: 'application/json',
        },
        {
          method: 'POST',
          path: `/sandboxes/${id}/files/move`,
          data: { src: '/home/user/t/a', dest: '/home/user/t/b' },
          contentType: 'application/json',
        },
        { method: 'POST', path: `/sandboxes/${id}/mkdir?path=/home/user/t/pwned` },
        { method: 'GET', path: `/sandboxes/${id}/stat?path=/home/user/t/x` },
      ];

      for (const route of proxyRoutes) {
        const resp = await request.fetch(route.path, {
          method: route.method,
          headers: {
            ...otherHeaders,
            ...(route.contentType ? { 'Content-Type': route.contentType } : {}),
          },
          data: route.data,
        });
        expect(resp.status(), `${route.method} ${route.path}`).toBe(404);
      }
    } finally {
      await deleteSandbox(id).catch(() => undefined);
      if (otherTenantId) {
        await request.delete(`/admin/tenants/${otherTenantId}`, {
          headers: { 'X-Api-Key': ADMIN_API_KEY },
        });
      }
    }
  });

  test('admin key can create and list without minting a tenant key', async ({ request }) => {
    const admin = adminClient();
    const record = await admin.createSandbox({ egress: 'public' });
    try {
      expect(record.id).toBeTruthy();

      const list = await request.get('/sandboxes', {
        headers: { 'X-Api-Key': ADMIN_API_KEY },
      });
      expect(list.status()).toBe(200);
      const body = (await list.json()) as Array<{ id: string }>;
      expect(body.some((s) => s.id === record.id)).toBe(true);
    } finally {
      await admin.deleteSandbox(record.id).catch(() => undefined);
    }
  });

  test('tenant cannot call admin routes', async ({ request }) => {
    const key = await getApiKey();
    const resp = await request.get('/admin/tenants', {
      headers: { 'X-Api-Key': key },
    });
    expect(resp.status()).toBe(403);
  });

  test('tenant cannot claim another tenant client-supplied sandbox ID', async ({ request }) => {
    const id = randomUUID();
    const ownerKey = await getApiKey();
    let otherTenantId: string | undefined;

    const created = await request.post('/sandboxes', {
      headers: { 'X-Api-Key': ownerKey, 'Content-Type': 'application/json' },
      data: { id },
    });
    expect(created.status()).toBe(201);

    try {
      const other = await request.post('/admin/tenants', {
        headers: { 'X-Api-Key': ADMIN_API_KEY, 'Content-Type': 'application/json' },
        data: { name: `claim-${Date.now()}` },
      });
      expect(other.status()).toBe(201);
      const otherBody = await other.json();
      otherTenantId = otherBody.tenant.id as string;
      const otherKey = otherBody.key.api_key as string;

      const claim = await request.post('/sandboxes', {
        headers: { 'X-Api-Key': otherKey, 'Content-Type': 'application/json' },
        data: { id },
      });
      expect(claim.status()).toBe(409);

      const ownerGet = await request.get(`/sandboxes/${id}`, {
        headers: { 'X-Api-Key': ownerKey },
      });
      expect(ownerGet.status()).toBe(200);
    } finally {
      await deleteSandbox(id).catch(() => undefined);
      if (otherTenantId) {
        await request.delete(`/admin/tenants/${otherTenantId}`, {
          headers: { 'X-Api-Key': ADMIN_API_KEY },
        });
      }
    }
  });
});

test.describe('Tenant quota', () => {
  test('parallel creates stop at max_sandboxes', async () => {
    // Only the first create should reach the runner.
    await expectParallelCreatesStopAtQuota(1, 2);
  });
});

test.describe('Healthz', () => {
  test('returns ok without auth', async ({ request }) => {
    const resp = await request.get('/healthz');
    expect(resp.status()).toBe(200);
    const body = await resp.json();
    expect(body.status).toBe('ok');
  });
});
