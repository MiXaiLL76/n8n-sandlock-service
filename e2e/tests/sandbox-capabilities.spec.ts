import { test, expect } from '@playwright/test';
import './matchers';
import { createSandbox, deleteSandbox, exec, execWithTransientRetry } from './helpers';

// The service and every sandbox process run as uid 1000 in a container with no
// capability, so nothing is effective. The bounding set is where a restored
// capability would show up.
const NO_CAPABILITIES = '0000000000000000';

test.describe('sandbox capability policy', () => {
  test('daemon and user processes have no capabilities and cannot gain privileges', async () => {
    const id = await createSandbox();
    try {
      // $PPID is the daemon of the sandbox. Seccomp 2 is a filter: the one of
      // sandlock.
      const result = await execWithTransientRetry(
        id,
        `for pid in $PPID self; do ` +
          `awk '$1 == "CapEff:" || $1 == "CapBnd:" || $1 == "NoNewPrivs:" || $1 == "Seccomp:" { print $2 }' /proc/$pid/status; ` +
          `done`,
      );
      expect(result).toHaveSucceeded();
      expect(result.stdout.trim().split(/\s+/)).toEqual([
        NO_CAPABILITIES,
        NO_CAPABILITIES,
        '1',
        '2',
        NO_CAPABILITIES,
        NO_CAPABILITIES,
        '1',
        '2',
      ]);
    } finally {
      await deleteSandbox(id);
    }
  });

  // An empty bounding set alone leaves the path to root open: a setuid-root
  // binary still makes the caller uid 0, and uid 0 owns /usr/local whatever its
  // capabilities. This pins the three things that close it.
  test('has no path to root', async () => {
    const id = await createSandbox();
    try {
      const uid = await execWithTransientRetry(id, 'id -u');
      expect(uid).toHaveSucceeded();
      expect(uid.stdout.trim()).not.toBe('0');

      // Every directory a sandbox can read, not just the ones on PATH: a
      // setuid binary escalates through its absolute path. $HOME covers the
      // venv and the npm prefix, which are copied for each sandbox.
      const escalation = await exec(
        id,
        'command -v sudo; find /usr /bin /sbin /lib /lib64 /shared "$HOME" -perm /4000 -type f 2>/dev/null',
        { timeoutMs: 120_000 },
      );
      expect(escalation.stdout.trim(), 'expected no sudo and no setuid binary').toBe('');

      const write = await exec(id, 'touch /usr/local/bin/escalated');
      expect(write.exitCode, 'expected a write to /usr/local/bin to be refused').not.toBe(0);
      expect(write.stderr).toMatch(/Permission denied/);
    } finally {
      await deleteSandbox(id);
    }
  });
});

// A user namespace would hand uid 1000 every capability inside it, and with
// them the kernel interfaces gated on those capabilities.
test.describe('sandbox namespace policy', () => {
  test('cannot create a user namespace', async () => {
    const id = await createSandbox();
    try {
      // Positive control. Without it the assertion below also passes when
      // unshare is missing from the image.
      const tool = await execWithTransientRetry(id, 'command -v unshare');
      expect(tool, 'expected unshare to be available').toHaveSucceeded();

      const created = await exec(id, 'unshare --user true');
      expect(created.exitCode, 'expected user namespace creation to be refused').not.toBe(0);
      expect(created.stderr).toMatch(/Operation not permitted/);
    } finally {
      await deleteSandbox(id);
    }
  });
});
