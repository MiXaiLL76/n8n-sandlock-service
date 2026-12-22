import { test, expect } from '@playwright/test';
import type { CodeTaskEvent } from '@n8n/sandbox-client';
import { DATA_DIR, HAS_COMPOSE, NEEDS_COMPOSE, client, ensureTenantAuth, processesWith } from './helpers';

test.describe.configure({ timeout: 120_000 });

// taskInput returns a task of the n8n Code node, in version 1 of the n8n task
// format (@n8n/code-task-contract), for the workflow "Trigger -> Code".
function taskInput(code: string, fields: Record<string, unknown> = {}): string {
  const items = [{ json: { a: 1 } }, { json: { a: 2 } }];
  const trigger = {
    id: '1',
    name: 'Trigger',
    type: 'n8n-nodes-base.manualTrigger',
    typeVersion: 1,
    position: [0, 0],
    parameters: {},
  };
  const node = { id: '2', name: 'Code', type: 'n8n-nodes-base.code', typeVersion: 2, position: [200, 0], parameters: {} };
  return JSON.stringify({
    version: 1,
    taskId: 'e2e',
    language: 'javascript',
    code,
    nodeMode: 'runOnceForAllItems',
    continueOnFail: false,
    data: {
      workflow: {
        id: 'w1',
        name: 'e2e',
        active: false,
        nodes: [trigger, node],
        connections: { Trigger: { main: [[{ node: 'Code', type: 'main', index: 0 }]] } },
        staticData: {},
      },
      inputData: { main: [items] },
      connectionInputSource: { main: [{ previousNode: 'Trigger' }] },
      node,
      runExecutionData: {
        resultData: {
          runData: {
            Trigger: [{ startTime: 1, executionTime: 1, executionIndex: 0, source: [], data: { main: [items] } }],
          },
        },
        executionData: {
          contextData: {},
          nodeExecutionStack: [],
          metadata: {},
          waitingExecution: {},
          waitingExecutionSource: {},
        },
      },
      runIndex: 0,
      itemIndex: 0,
      activeNodeName: 'Code',
      siblingParameters: {},
      mode: 'manual',
      envProviderState: { isProcessAvailable: true, isEnvAccessBlocked: false, env: {} },
      defaultReturnRunIndex: -1,
      selfData: {},
      contextNodeName: 'Code',
      additionalData: {
        executionId: '42',
        restApiUrl: 'http://n8n/rest',
        instanceBaseUrl: 'http://n8n/',
        formWaitingBaseUrl: 'http://n8n/form-waiting',
        webhookBaseUrl: 'http://n8n/webhook',
        webhookWaitingBaseUrl: 'http://n8n/webhook-waiting',
        webhookTestBaseUrl: 'http://n8n/webhook-test',
        variables: { region: 'eu' },
      },
    },
    ...fields,
  });
}

let taskCount = 0;

async function runTask(sandboxId: string, input: string, timeoutMs = 30_000): Promise<CodeTaskEvent[]> {
  const events: CodeTaskEvent[] = [];
  const stream = await client.runCodeTask(sandboxId, {
    spec: { taskId: `t_${Date.now()}_${taskCount++}`, timeoutMs },
    taskInput: input,
  });
  for await (const event of stream) events.push(event);
  return events;
}

type TaskResult = { version: number; status: string; result?: unknown; console?: { entries: string[][] } };

// resultOf returns the result file of a task that completed.
function resultOf(events: CodeTaskEvent[]): TaskResult {
  const last = events.at(-1);
  expect(last?.type, JSON.stringify(events)).toBe('done');
  return (last as { result: TaskResult }).result;
}

// The code daemons that run in the container of the service. The command
// line of a code daemon does not name its sandbox, so the tests count them.
const codeDaemons = (): number => processesWith('code-daemon').length;

// The vm context of a task is no boundary, so a task can take the process.
const takeProcess = "const p = this.constructor.constructor('return process')();\n";

test.describe('code sandbox', () => {
  const name = `e2e-code-${Date.now()}`;
  const settings = {
    name,
    runtime: 'n8n-js' as const,
    runtimeVersion: '3.4.3',
    maxConcurrency: 2,
    memoryMb: 512,
  };
  let sandboxId = '';

  test.beforeAll(async () => {
    await ensureTenantAuth();
    const sandbox = await client.createCodeSandbox(settings);
    expect(sandbox.created).toBe(true);
    expect(sandbox.state).toBe('ready');
    sandboxId = sandbox.id;
  });

  test.afterAll(async () => {
    await client.deleteCodeSandboxByName(name);
    await client.deleteCodeSandboxByName(`${name}-loop`);
  });

  test('a create starts no process', async () => {
    test.skip(!HAS_COMPOSE, NEEDS_COMPOSE);
    const before = codeDaemons();
    const fresh = await client.createCodeSandbox({ ...settings, name: `${name}-fresh` });
    try {
      expect(codeDaemons()).toBe(before);
    } finally {
      await client.deleteCodeSandbox(fresh.id);
    }
  });

  test('a create of the same name returns the same sandbox', async () => {
    const again = await client.createCodeSandbox(settings);
    expect(again.id).toBe(sandboxId);
    expect(again.created).toBe(false);
    await expect(client.createCodeSandbox({ ...settings, memoryMb: 600 })).rejects.toMatchObject({
      status: 409,
      reason: 'sandbox_settings_mismatch',
    });
  });

  test('a create returns its limits and refuses a limit over the maximum', async () => {
    const again = await client.createCodeSandbox(settings);
    expect(again.limits).toMatchObject({ maxConcurrency: 2, memoryMb: 512 });
    await expect(
      client.createCodeSandbox({ ...settings, name: `${name}-lanes`, maxConcurrency: 33 }),
    ).rejects.toMatchObject({ status: 400 });
  });

  test('the output files of a finished task can be downloaded and deleted', async () => {
    const events = await runTask(sandboxId, taskInput('return [{ json: { n: 42 } }];'));
    const done = events.at(-1) as { type: string; taskId: string };
    expect(done, JSON.stringify(events)).toMatchObject({ type: 'done', outputs: [{ path: 'result.json' }] });

    const chunks: Buffer[] = [];
    for await (const chunk of await client.downloadCodeTaskOutput(sandboxId, done.taskId, 'result.json')) {
      chunks.push(Buffer.from(chunk));
    }
    expect(JSON.parse(Buffer.concat(chunks).toString('utf-8'))).toMatchObject({ version: 1 });

    await client.deleteCodeTaskOutputs(sandboxId, done.taskId);
    await expect(client.downloadCodeTaskOutput(sandboxId, done.taskId, 'result.json')).rejects.toMatchObject({
      status: 404,
    });
    // A second delete also succeeds.
    await client.deleteCodeTaskOutputs(sandboxId, done.taskId);
  });

  test('the n8n-python runtime is refused', async () => {
    await expect(
      client.createCodeSandbox({ ...settings, name: `${name}-python`, runtime: 'n8n-python' }),
    ).rejects.toMatchObject({ status: 502 });
  });

  test('a task reads the workflow data and returns items', async () => {
    const events = await runTask(
      sandboxId,
      taskInput(
        "console.log('hello', { x: 1 });\n" +
          "return $input.all().map((item) => ({ json: { double: item.json.a * 2, first: $('Trigger').first().json.a," +
          ' region: $vars.region, execution: $execution.id } }));',
      ),
    );
    expect(events[0]?.type).toBe('accepted');
    const result = resultOf(events);
    expect(result.version).toBe(1);
    expect(result.status).toBe('success');
    expect(result.result).toEqual([
      { json: { double: 2, first: 1, region: 'eu', execution: '42' } },
      { json: { double: 4, first: 1, region: 'eu', execution: '42' } },
    ]);
    expect(result.console).toEqual({ entries: [["'hello'", '{"x":1}']] });
  });

  test('a task runs one time for each item', async () => {
    const events = await runTask(
      sandboxId,
      taskInput('return { json: { value: $json.a + 10 } };', { nodeMode: 'runOnceForEachItem' }),
    );
    expect(resultOf(events).result).toEqual([
      { json: { value: 11 }, pairedItem: { item: 0 } },
      { json: { value: 12 }, pairedItem: { item: 1 } },
    ]);
  });

  test('an error of the code is a user error with its line', async () => {
    const events = await runTask(sandboxId, taskInput("const a = 1;\nthrow new TypeError('broken');"));
    expect(events.at(-1)).toMatchObject({
      type: 'error',
      code: 'user_error',
      userError: { message: 'broken [line 2]', description: 'TypeError', lineNumber: 2 },
      result: { version: 1, status: 'error' },
    });
  });

  test('tasks run at the same time', async () => {
    const slow = taskInput('await new Promise((resolve) => setTimeout(resolve, 1500)); return [{ json: { ok: true } }];');
    const started = Date.now();
    const both = await Promise.all([runTask(sandboxId, slow), runTask(sandboxId, slow)]);
    for (const events of both) expect(resultOf(events).result).toEqual([{ json: { ok: true } }]);
    expect(Date.now() - started).toBeLessThan(2900);
  });

  test('a task is confined to its sandbox', async () => {
    const probe =
      takeProcess +
      "const fs = p.getBuiltinModule('fs');\n" +
      "const net = p.getBuiltinModule('net');\n" +
      "const read = (file) => { try { fs.readFileSync(file); return 'read'; } catch (e) { return e.code; } };\n" +
      "const list = (dir) => { try { fs.readdirSync(dir); return 'listed'; } catch (e) { return e.code; } };\n" +
      "const write = (file) => { try { fs.writeFileSync(file, 'x'); return 'written'; } catch (e) { return e.code; } };\n" +
      'const connect = (host, port) => new Promise((resolve) => {\n' +
      '  const socket = net.connect({ host, port, timeout: 3000 });\n' +
      "  socket.on('connect', () => { socket.destroy(); resolve('connected'); });\n" +
      "  socket.on('timeout', () => { socket.destroy(); resolve('timeout'); });\n" +
      "  socket.on('error', (e) => resolve(e.code));\n" +
      '});\n' +
      'let serviceSecrets = 0;\n' +
      "for (const pid of fs.readdirSync('/proc').filter((n) => /^[0-9]+$/.test(n))) {\n" +
      "  try { if (fs.readFileSync('/proc/' + pid + '/environ', 'utf8').includes('SANDBOX_API_KEYS')) serviceSecrets++; } catch {}\n" +
      '}\n' +
      'return [{ json: {\n' +
      `  database: read('${DATA_DIR}/api.db'),\n` +
      `  dataDir: list('${DATA_DIR}'),\n` +
      `  sandboxes: list('${DATA_DIR}/sandboxes'),\n` +
      "  shadow: read('/etc/shadow'),\n" +
      "  template: list('/opt/sandbox/template'),\n" +
      "  runtime: write('/opt/sandbox/code-runtime/n8n-js/runtime.cjs'),\n" +
      "  hostTmp: write('/tmp/x'),\n" +
      "  ownTmp: write(p.env.TMPDIR + '/x'),\n" +
      '  environment: Object.keys(p.env).sort(),\n' +
      "  api: await connect('127.0.0.1', 8080),\n" +
      "  internet: await connect('1.1.1.1', 443),\n" +
      '  serviceSecrets,\n' +
      '} }];\n';
    const [{ json: seen }] = resultOf(await runTask(sandboxId, taskInput(probe))).result as Array<{
      json: Record<string, unknown>;
    }>;
    for (const key of ['database', 'dataDir', 'sandboxes', 'shadow', 'template', 'runtime', 'hostTmp']) {
      expect(seen[key], key).toBe('EACCES');
    }
    expect(seen.ownTmp).toBe('written');
    expect(seen.environment).toEqual(['HOME', 'NODE_ENV', 'PATH', 'TMPDIR']);
    expect(seen.api).not.toBe('connected');
    expect(seen.internet).not.toBe('connected');
    expect(seen.serviceSecrets).toBe(0);
  });

  test('a cancel ends a task that waits', async () => {
    const stream = await client.runCodeTask(sandboxId, {
      spec: { taskId: 't_cancel', timeoutMs: 30_000 },
      taskInput: taskInput('await new Promise((resolve) => setTimeout(resolve, 20000)); return [];'),
    });
    const events: CodeTaskEvent[] = [];
    for await (const event of stream) {
      events.push(event);
      if (event.type === 'accepted') await client.cancelCodeTask(sandboxId, 't_cancel');
    }
    expect(events.at(-1)).toMatchObject({ type: 'error', code: 'cancelled' });
  });

  test('a loop that never ends gets a timeout, and the sandbox can be deleted', async () => {
    const before = HAS_COMPOSE ? codeDaemons() : 0;
    const loop = await client.createCodeSandbox({ ...settings, name: `${name}-loop` });
    const events = await runTask(loop.id, taskInput('while (true) {}'), 2000);
    expect(events.at(-1)).toMatchObject({ type: 'error', code: 'timeout' });
    await client.deleteCodeSandbox(loop.id);
    if (HAS_COMPOSE) expect(codeDaemons()).toBe(before);
  });

  test('a delete removes the sandbox and its processes', async () => {
    const before = HAS_COMPOSE ? codeDaemons() : 0;
    const gone = await client.createCodeSandbox({ ...settings, name: `${name}-gone` });
    expect(resultOf(await runTask(gone.id, taskInput('return [];'))).status).toBe('success');
    if (HAS_COMPOSE) expect(codeDaemons()).toBe(before + 1);
    await client.deleteCodeSandbox(gone.id);
    if (HAS_COMPOSE) expect(codeDaemons()).toBe(before);
    await expect(runTask(gone.id, taskInput('return [];'))).rejects.toMatchObject({ status: 404 });
  });
});
