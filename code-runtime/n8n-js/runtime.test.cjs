"use strict";

const assert = require("node:assert/strict");
const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");
const { PassThrough } = require("node:stream");
const { test } = require("node:test");

const runtime = require("./runtime.cjs");

// taskInput returns a task input in the format of version 1 of
// @n8n/code-task-contract, for a workflow "Trigger -> Code".
function taskInput(code, changes = {}) {
	const items = changes.items ?? [{ json: { a: 1 } }, { json: { a: 2 } }];
	const trigger = {
		id: "1", name: "Trigger", type: "n8n-nodes-base.manualTrigger", typeVersion: 1, position: [0, 0], parameters: {},
	};
	const node = {
		id: "2", name: "Code", type: "n8n-nodes-base.code", typeVersion: 2, position: [200, 0], parameters: {},
	};
	return {
		version: 1,
		taskId: "task-1",
		language: "javascript",
		code,
		nodeMode: "runOnceForAllItems",
		continueOnFail: false,
		data: {
			workflow: {
				id: "w1", name: "Test", active: false, nodes: [trigger, node],
				connections: { Trigger: { main: [[{ node: "Code", type: "main", index: 0 }]] } },
				staticData: {},
			},
			inputData: { main: [items] },
			connectionInputSource: { main: [{ previousNode: "Trigger" }] },
			node,
			runExecutionData: {
				resultData: {
					runData: { Trigger: [{ startTime: 1, executionTime: 1, executionIndex: 0, source: [], data: { main: [items] } }] },
				},
				executionData: {
					contextData: {}, nodeExecutionStack: [], metadata: {}, waitingExecution: {}, waitingExecutionSource: {},
				},
			},
			runIndex: 0,
			itemIndex: 0,
			activeNodeName: "Code",
			siblingParameters: {},
			mode: "manual",
			envProviderState: { isProcessAvailable: true, isEnvAccessBlocked: false, env: {} },
			defaultReturnRunIndex: -1,
			selfData: {},
			contextNodeName: "Code",
			additionalData: {
				executionId: "42",
				restApiUrl: "http://n8n/rest",
				instanceBaseUrl: "http://n8n/",
				formWaitingBaseUrl: "http://n8n/form-waiting",
				webhookBaseUrl: "http://n8n/webhook",
				webhookWaitingBaseUrl: "http://n8n/webhook-waiting",
				webhookTestBaseUrl: "http://n8n/webhook-test",
				variables: { region: "eu" },
			},
		},
		...changes.fields,
	};
}

// The values of a task come from its vm context, so their prototypes are not
// the ones of this file. plain makes them comparable.
const plain = (value) => JSON.parse(JSON.stringify(value));

async function run(code, changes) {
	const taskConsole = runtime.createTaskConsole();
	const outcome = await runtime.runCode(runtime.checkTaskInput(taskInput(code, changes)), taskConsole.console);
	return { outcome, console: taskConsole.output() };
}

test("all items: the code reads the workflow data", async () => {
	const { outcome } = await run(
		"return $input.all().map((item) => ({ json: { double: item.json.a * 2, first: $('Trigger').first().json.a," +
			" region: $vars.region, execution: $execution.id, mode: $execution.mode, previous: $prevNode.name } }));",
	);
	assert.deepEqual(plain(outcome), {
		ok: true,
		result: [
			{ json: { double: 2, first: 1, region: "eu", execution: "42", mode: "test", previous: "Trigger" } },
			{ json: { double: 4, first: 1, region: "eu", execution: "42", mode: "test", previous: "Trigger" } },
		],
	});
});

test("all items: null becomes no items", async () => {
	assert.deepEqual(plain((await run("return null;")).outcome), { ok: true, result: [] });
});

test("each item: one output item for each input item, without the items the code drops", async () => {
	const { outcome } = await run("if ($json.a === 2) return undefined; return { value: $json.a + 10, index: $itemIndex };", {
		fields: { nodeMode: "runOnceForEachItem" },
		items: [{ json: { a: 1 } }, { json: { a: 2 } }, { json: { a: 3 } }],
	});
	assert.deepEqual(plain(outcome), {
		ok: true,
		result: [
			{ json: { value: 11, index: 0 }, pairedItem: { item: 0 } },
			{ json: { value: 13, index: 2 }, pairedItem: { item: 2 } },
		],
	});
});

test("each item: a chunk keeps the indexes of the full input", async () => {
	const { outcome } = await run("return { json: { a: $json.a, index: $itemIndex } };", {
		fields: { nodeMode: "runOnceForEachItem", chunk: { startIndex: 5, count: 2 } },
	});
	assert.deepEqual(plain(outcome), {
		ok: true,
		result: [
			{ json: { a: 1, index: 5 }, pairedItem: { item: 5 } },
			{ json: { a: 2, index: 6 }, pairedItem: { item: 6 } },
		],
	});
});

test("each item: json and binary of the returned item are kept", async () => {
	const { outcome } = await run("return { json: { a: 1 }, binary: { file: { data: 'eA==' } } };", {
		fields: { nodeMode: "runOnceForEachItem" },
		items: [{ json: {} }],
	});
	assert.deepEqual(plain(outcome.result), [{ json: { a: 1 }, pairedItem: { item: 0 }, binary: { file: { data: "eA==" } } }]);
});

test("a thrown error becomes a user error with the type and the line", async () => {
	const { outcome } = await run("const a = 1;\nthrow new TypeError('broken thing');");
	assert.equal(outcome.ok, false);
	assert.equal(outcome.error.message, "broken thing [line 2]");
	assert.equal(outcome.error.description, "TypeError");
	assert.equal(outcome.error.lineNumber, 2);
});

test("a plain Error has no description", async () => {
	const { outcome } = await run("throw new Error('plain');");
	assert.equal(outcome.error.message, "plain [line 1]");
	assert.equal(outcome.error.description, null);
});

test("a syntax error is a user error", async () => {
	const { outcome } = await run("return [;");
	assert.equal(outcome.ok, false);
	assert.equal(outcome.error.description, "SyntaxError");
});

test("a thrown value that is not an error is a user error", async () => {
	const { outcome } = await run("throw { reason: 'x' };");
	assert.equal(outcome.error.message, '{"reason":"x"}');
});

test("an error of a built-in keeps its fields in the result file", async () => {
	const { outcome, console } = await run("return $('Missing').all();");
	assert.equal(outcome.ok, false);
	const file = runtime.resultFile(outcome, console);
	assert.equal(file.error.message, "Referenced node doesn't exist");
	assert.equal(file.error.context.descriptionKey, "nodeNotFound");
	assert.equal(JSON.parse(file.content).status, "error");
});

test("continue on fail turns the error into an item", async () => {
	const all = await run("throw new Error('soft');", { fields: { continueOnFail: true } });
	assert.deepEqual(plain(all.outcome), { ok: true, result: [{ json: { error: "soft [line 1]" } }] });

	const each = await run("if ($json.a === 1) throw new Error('soft'); return { ok: true };", {
		fields: { continueOnFail: true, nodeMode: "runOnceForEachItem" },
	});
	assert.deepEqual(plain(each.outcome.result), [
		{ json: { error: "soft [line 1]" }, pairedItem: { item: 0 } },
		{ json: { ok: true }, pairedItem: { item: 1 } },
	]);
});

test("the tasks do not share globals", async () => {
	await run("globalThis.leak = 1; return [];");
	const { outcome } = await run("return [{ json: { leak: typeof leak } }];");
	assert.deepEqual(plain(outcome.result), [{ json: { leak: "undefined" } }]);
});

test("additional properties are globals of the code", async () => {
	const { outcome } = await run("return [{ json: { query } }];", { fields: { additionalProperties: { query: "q" } } });
	assert.deepEqual(plain(outcome.result), [{ json: { query: "q" } }]);
});

test("the console records log calls only", async () => {
	const { console } = await run(
		"console.log('text', 5, { a: [1] }, undefined, null); console.warn('no'); console.error('no'); return [];",
	);
	assert.deepEqual(console, { entries: [["'text'", "5", '{"a":[1]}', "null", "null"]] });
});

test("the console keeps 100 entries and marks the rest as truncated", async () => {
	const { console } = await run("for (let i = 0; i < 150; i++) console.log(i); return [];");
	assert.equal(console.entries.length, 100);
	assert.equal(console.truncated, true);
	assert.deepEqual(console.entries[99], ["99"]);
});

test("a long console entry is cut", async () => {
	const { console } = await run("console.log('a'.repeat(100000), 'next'); return [];");
	const [entry] = console.entries;
	assert.equal(entry.length, 1);
	assert.ok(entry[0].endsWith("... [truncated]"));
	assert.ok(entry[0].length <= 64 * 1024 + "... [truncated]".length);
});

test("the result file of a success has the version, the result and the console", async () => {
	const { outcome, console } = await run("console.log('x'); return [{ json: { ok: true } }];");
	const file = runtime.resultFile(outcome, console);
	assert.equal(file.error, undefined);
	assert.deepEqual(JSON.parse(file.content), {
		version: 1,
		status: "success",
		result: [{ json: { ok: true } }],
		console: { entries: [["'x'"]] },
	});
});

test("a result that JSON cannot hold becomes an error result", async () => {
	const { outcome, console } = await run("const loop = {}; loop.self = loop; return [{ json: loop }];");
	const file = runtime.resultFile(outcome, console);
	assert.equal(JSON.parse(file.content).status, "error");
	assert.match(file.error.message, /circular/i);
});

test("the input check names the version and the fields", () => {
	assert.throws(() => runtime.checkTaskInput({ ...taskInput("x"), version: 2 }), /unsupported version 2, expected version 1/);
	assert.throws(() => runtime.checkTaskInput(null), /unsupported version undefined/);
	assert.throws(() => runtime.checkTaskInput({ ...taskInput("x"), language: "python" }), /language: expected javascript/);
	assert.throws(() => runtime.checkTaskInput({ ...taskInput("x"), code: "" }), /code: expected text/);
	assert.throws(() => runtime.checkTaskInput({ ...taskInput("x"), nodeMode: "runCode" }), /nodeMode/);
	assert.throws(() => runtime.checkTaskInput({ ...taskInput("x"), chunk: { startIndex: 0, count: 1 } }), /chunk: only allowed/);
	assert.throws(() => runtime.checkTaskInput({ ...taskInput("x"), data: [] }), /data: expected an object/);
});

test("a control message with a large error is cut to fit", () => {
	const error = { message: "m".repeat(600 * 1024), description: "d".repeat(600 * 1024), stack: "s", lineNumber: 3 };
	const line = runtime.serializeMessage({ type: "error", taskId: "t", error });
	assert.ok(Buffer.byteLength(line) <= 512 * 1024);
	const message = JSON.parse(line);
	assert.equal(message.error.message.length, 32 * 1024);
	assert.equal(message.error.lineNumber, 3);
	assert.equal(message.error.stack, undefined);
});

// serve starts the control protocol on a pair of streams and returns a
// function that sends one message and a function that reads the next one.
function serve() {
	const toRuntime = new PassThrough();
	const fromRuntime = new PassThrough();
	const control = Object.assign(toRuntime, { write: (chunk) => fromRuntime.write(chunk) });
	const lines = [];
	const waiting = [];
	let partial = "";
	fromRuntime.on("data", (chunk) => {
		const parts = `${partial}${chunk}`.split("\n");
		partial = parts.pop();
		for (const line of parts) {
			const message = JSON.parse(line);
			const waiter = waiting.shift();
			if (waiter) waiter(message);
			else lines.push(message);
		}
	});
	runtime.serveTasks(control);
	return {
		send: (message) => PassThrough.prototype.write.call(toRuntime, `${JSON.stringify(message)}\n`),
		next: () => (lines.length > 0 ? Promise.resolve(lines.shift()) : new Promise((resolve) => waiting.push(resolve))),
	};
}

function taskDirectory(input) {
	const directory = fs.mkdtempSync(path.join(os.tmpdir(), "task-"));
	fs.mkdirSync(path.join(directory, "in"));
	fs.mkdirSync(path.join(directory, "out"));
	fs.writeFileSync(path.join(directory, "in", "task.json"), typeof input === "string" ? input : JSON.stringify(input));
	return directory;
}

test("the control protocol: ready, then one message for each task", async (t) => {
	const { send, next } = serve();
	assert.deepEqual(await next(), { type: "ready" });

	const done = taskDirectory(taskInput("return [{ json: { ok: true } }];"));
	const failed = taskDirectory(taskInput("throw new RangeError('no');"));
	const invalid = taskDirectory("not JSON");
	t.after(() => [done, failed, invalid].forEach((directory) => fs.rmSync(directory, { recursive: true, force: true })));

	send({ type: "unknown" });
	send({ type: "start", taskId: "a", dir: done });
	assert.deepEqual(await next(), { type: "done", taskId: "a" });
	const result = JSON.parse(fs.readFileSync(path.join(done, "out", "result.json"), "utf8"));
	assert.deepEqual(result.result, [{ json: { ok: true } }]);

	send({ type: "start", taskId: "b", dir: failed });
	const error = await next();
	assert.equal(error.type, "error");
	assert.equal(error.taskId, "b");
	assert.equal(error.error.message, "no [line 1]");
	assert.equal(JSON.parse(fs.readFileSync(path.join(failed, "out", "result.json"), "utf8")).status, "error");

	send({ type: "start", taskId: "c", dir: invalid });
	const refused = await next();
	assert.equal(refused.type, "error");
	assert.equal(fs.existsSync(path.join(invalid, "out", "result.json")), false);
});
