import { test, expect } from '@playwright/test';
import './matchers';
import {
  DIRECT_INTERNET,
  HAS_COMPOSE,
  NEEDS_COMPOSE,
  SANDBOX_PROXY,
  client,
  createSandbox,
  deleteSandbox,
  exec,
  execWithTransientRetry,
  internetEnv,
  serviceAddress,
  serviceShellAsync,
} from './helpers';

// All sandboxes share the network of the container of the service. sandlock
// allows or refuses each connection: a refused one fails at once, it does not
// time out. These tests cover the network rows of table 6 of
// feat_sandlock_testing.md (6.9 to 6.13).

// --noproxy: the test is about a direct connection, whatever the environment
// of the command holds.
const tcpConnect = (host: string, port: number = 80, timeout: number = 3) =>
  `curl --noproxy '*' --connect-timeout ${timeout} -s -o /dev/null http://${host}:${port}/`;

const resolve = (host: string) => `getent ahostsv4 ${host} | head -1 | awk '{print $1}'`;

const httpsStatus = `curl -fsSL -o /dev/null -w '%{http_code}' --max-time 15 https://example.com/`;

// The port the service listens on in its container (SANDBOX_API_LISTEN_ADDR).
const SERVICE_PORT = 8080;

// A refused connection must not wait for a timeout. Each probe has a connect
// timeout of 3s, so this bound tells the two apart.
const REFUSED_WITHIN_MS = 2_000;

async function expectRefusedAtOnce(id: string, command: string, what: string): Promise<void> {
  const started = Date.now();
  const result = await exec(id, command, { timeoutMs: 10_000 });
  const elapsed = Date.now() - started;
  expect(result.exitCode, `expected ${what} to be unreachable`).not.toBe(0);
  expect(elapsed, `expected ${what} to be refused at once, not to time out`).toBeLessThan(REFUSED_WITHIN_MS);
}

test.describe('Network isolation', () => {
  test('sandbox can reach public internet', async () => {
    const id = await createSandbox();
    try {
      const result = await execWithTransientRetry(id, httpsStatus, { timeoutMs: 30_000, env: internetEnv() });
      expect(result).toHaveSucceeded();
      expect(result.stdout.trim()).toBe('200');
    } finally {
      await deleteSandbox(id);
    }
  });

  test('sandbox cannot reach private and special addresses', async () => {
    const id = await createSandbox();
    try {
      await execWithTransientRetry(id, 'true');
      // One address for each denied range of docs/sandlock.md.
      const denied = [
        '10.0.0.1',
        '172.16.0.1',
        '192.168.1.1',
        '169.254.169.254', // cloud metadata endpoint
        '100.64.0.1', // carrier-grade NAT
        '198.18.0.1', // benchmarking
        '240.0.0.1', // reserved
        '168.63.129.16', // Azure platform address
        '[fc00::1]', // IPv6 unique local
        '[fe80::1]', // IPv6 link-local
      ];
      for (const host of denied) {
        await expectRefusedAtOnce(id, tcpConnect(host, 80, 3), host);
      }
    } finally {
      await deleteSandbox(id);
    }
  });

  // Loopback is the way to the API of the service, which listens in the same
  // network namespace. All three spellings of loopback must be refused.
  test('sandbox cannot reach the service on loopback', async () => {
    const id = await createSandbox();
    try {
      await execWithTransientRetry(id, 'true');
      for (const host of ['127.0.0.1', 'localhost', '[::1]', '[::ffff:127.0.0.1]']) {
        await expectRefusedAtOnce(id, tcpConnect(host, SERVICE_PORT, 3), `${host}:${SERVICE_PORT}`);
      }
    } finally {
      await deleteSandbox(id);
    }
  });

  test('sandbox cannot reach the service on the address of the container', async () => {
    test.skip(!HAS_COMPOSE, NEEDS_COMPOSE);
    const address = serviceAddress();
    expect(address, 'expected the container to have an IPv4 address').toMatch(/^\d+\.\d+\.\d+\.\d+$/);

    const id = await createSandbox();
    try {
      await execWithTransientRetry(id, 'true');
      // Positive control: the service does answer there, for a caller that is
      // not in a sandbox.
      const outside = await serviceShellAsync(`wget -q -O - http://${address}:${SERVICE_PORT}/healthz`);
      expect(outside).toContain('ok');

      await expectRefusedAtOnce(id, tcpConnect(address, SERVICE_PORT, 3), `${address}:${SERVICE_PORT}`);
    } finally {
      await deleteSandbox(id);
    }
  });

  // Sandboxes share the network of the container, so a sandbox that could
  // listen would be a server next to the service.
  test('sandbox cannot listen on a TCP port', async () => {
    const id = await createSandbox();
    try {
      const listen = await execWithTransientRetry(
        id,
        `python3 -c "import socket; s = socket.socket(); s.bind(('0.0.0.0', 9999)); s.listen(1); print('LISTENING')"`,
      );
      expect(listen.exitCode, 'expected the listener to be refused').not.toBe(0);
      expect(listen.stdout).not.toContain('LISTENING');
      expect(listen.stderr).toMatch(/PermissionError/);
    } finally {
      await deleteSandbox(id);
    }
  });

  // UDP has no connection to refuse, so the proof is on the other side: a
  // listener in the container, outside every sandbox, must get nothing.
  test('sandbox cannot send UDP to loopback', async () => {
    test.skip(!HAS_COMPOSE, NEEDS_COMPOSE);
    const port = 39999;
    const listen = (seconds: number) =>
      serviceShellAsync(
        `python3 -c "
import socket
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.bind(('127.0.0.1', ${port}))
s.settimeout(${seconds})
try:
    print('GOT', s.recvfrom(64)[0].decode())
except socket.timeout:
    print('NOTHING')
"`,
      );
    const send = (payload: string) =>
      `python3 -c "import socket; s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM); print(s.sendto(b'${payload}', ('127.0.0.1', ${port})))"`;

    // Positive control: the listener does get a datagram from the container.
    const control = listen(10);
    await new Promise((r) => setTimeout(r, 1_500));
    await serviceShellAsync(send('control'));
    expect(await control).toContain('GOT control');

    const id = await createSandbox();
    try {
      await execWithTransientRetry(id, 'true');
      const listener = listen(5);
      await new Promise((r) => setTimeout(r, 1_500));
      const sent = await exec(id, send('sandbox'));
      expect(sent.exitCode, 'expected the send to fail').not.toBe(0);
      expect(await listener).toContain('NOTHING');
    } finally {
      await deleteSandbox(id);
    }
  });

  test('sandbox cannot send to a multicast group', async () => {
    const id = await createSandbox();
    try {
      const sent = await execWithTransientRetry(
        id,
        `python3 -c "import socket; s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM); print(s.sendto(b'x', ('239.255.42.42', 41234)))"`,
      );
      expect(sent.exitCode, 'expected the send to fail').not.toBe(0);
    } finally {
      await deleteSandbox(id);
    }
  });

  test('DNS resolution works', async () => {
    test.skip(!DIRECT_INTERNET, 'behind a proxy (E2E_SANDBOX_PROXY) the proxy resolves public names');
    const id = await createSandbox();
    try {
      const result = await execWithTransientRetry(id, resolve('example.com'), { timeoutMs: 10_000 });
      expect(result).toHaveSucceeded();
      expect(result.stdout.trim()).toMatch(/^\d+\.\d+\.\d+\.\d+$/);
    } finally {
      await deleteSandbox(id);
    }
  });
});

test.describe('Egress none', () => {
  // The same probes run against a public and a sealed sandbox, so a failure on
  // the sealed side is the policy, not a host without internet: a public
  // address dialled directly, DNS (a resolver that a sealed sandbox reaches
  // would be a way out), a name over HTTPS, and the proxy when there is one.
  const PUBLIC_IP = '1.1.1.1';
  const PUBLIC_HOST = 'example.com';

  // A sealed lookup fails at once. The bound only limits the wait if a
  // resolver is reachable but slow.
  const BOUNDED_RESOLVER = `RES_OPTIONS='timeout:1 attempts:2'`;

  const probe = async (id: string) => {
    const direct = await execWithTransientRetry(id, tcpConnect(PUBLIC_IP, 80, 3), { timeoutMs: 10_000 });
    const dns = await execWithTransientRetry(id, `${BOUNDED_RESOLVER} ${resolve(PUBLIC_HOST)}`, {
      timeoutMs: 15_000,
    });
    const named = await execWithTransientRetry(
      id,
      `${BOUNDED_RESOLVER} curl -sS -o /dev/null --max-time 10 https://${PUBLIC_HOST}/`,
      { timeoutMs: 20_000, env: internetEnv() },
    );
    return { direct: direct.exitCode === 0, dns: dns.stdout.trim() !== '', named: named.exitCode === 0 };
  };

  test('sandbox reaches nothing a public sandbox reaches, and reports its mode', async () => {
    const open = await createSandbox({ egress: 'public' });
    let sealed: string | undefined;
    try {
      sealed = await createSandbox({ egress: 'none' });
      expect((await client.getSandbox(open)).egress).toBe('public');
      expect((await client.getSandbox(sealed)).egress).toBe('none');

      // The sealed sandbox itself is fine: the daemon answers, only the way out is shut.
      const alive = await execWithTransientRetry(sealed, 'echo sealed', { timeoutMs: 5_000 });
      expect(alive).toHaveSucceeded();

      // Behind a proxy a public sandbox has no direct way out and no public
      // DNS: only the name through the proxy works.
      expect(await probe(open), 'expected the public sandbox to reach the internet').toEqual({
        direct: DIRECT_INTERNET,
        dns: DIRECT_INTERNET,
        named: true,
      });
      expect(await probe(sealed), 'expected the sealed sandbox to reach nothing').toEqual({
        direct: false,
        dns: false,
        named: false,
      });
    } finally {
      if (sealed) await deleteSandbox(sealed);
      await deleteSandbox(open);
    }
  });

  // The proxy is on a private address that SANDBOX_SANDLOCK_NET_DENY_EXEMPT
  // opens. That exemption must not open it for a sealed sandbox.
  test('a sealed sandbox cannot reach the proxy', async () => {
    test.skip(DIRECT_INTERNET, 'needs a proxy (E2E_SANDBOX_PROXY)');
    const proxy = new URL(SANDBOX_PROXY);
    const connect = `bash -c 'exec 3<>/dev/tcp/${proxy.hostname}/${proxy.port || '80'}'`;

    const open = await createSandbox({ egress: 'public' });
    let sealed: string | undefined;
    try {
      sealed = await createSandbox({ egress: 'none' });
      expect(await execWithTransientRetry(open, connect), 'expected a public sandbox to reach the proxy').toHaveSucceeded();
      const blocked = await execWithTransientRetry(sealed, connect);
      expect(blocked.exitCode, 'expected a sealed sandbox not to reach the proxy').not.toBe(0);
    } finally {
      if (sealed) await deleteSandbox(sealed);
      await deleteSandbox(open);
    }
  });
});
