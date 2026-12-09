// The n8n-js runtime of a code sandbox. It runs the tasks of the n8n Code
// node.
//
// The code daemon starts it one time for each sandbox and gives it a control
// socket on fd 3 (internal/codedaemon/worker_control.go). Each message is one
// line of JSON. For a "start" message the runtime reads in/task.json of the
// task directory, runs the code and writes out/result.json. The format of the
// two files is version 1 of the n8n package @n8n/code-task-contract.
//
// Tasks run at the same time in one process. Each task has its own vm
// context, which separates the globals of the tasks but is not a security
// boundary: sandlock confines the process.
"use strict";

const fs = require("node:fs/promises");
const net = require("node:net");
const path = require("node:path");
const vm = require("node:vm");
const { Workflow, WorkflowDataProxy, jsonStringify } = require("n8n-workflow");

const CONTROL_FD = 3;
const CONTRACT_VERSION = 1;
const NODE_MODES = ["runOnceForAllItems", "runOnceForEachItem"];

const MAX_CONSOLE_ENTRIES = 100;
// In UTF-16 code units, for all arguments of one console.log call.
const MAX_CONSOLE_ENTRY_LENGTH = 64 * 1024;
const CUT_MARKER = "... [truncated]";

// The code daemon stops the runtime on a larger control message.
const MAX_CONTROL_MESSAGE_BYTES = 512 * 1024;
// JSON can escape one character to 6 bytes, so two cut fields fit.
const MAX_CONTROL_ERROR_FIELD_LENGTH = 32 * 1024;

const isRecord = (value) => typeof value === "object" && value !== null && !Array.isArray(value);

// A value from user code can throw on each access, so this never throws.
function messageOf(error) {
	try {
		const message = error instanceof Error ? error.message : String(error);
		return typeof message === "string" ? message : "Unknown error";
	} catch {
		return "Unknown error";
	}
}

// ---------------------------------------------------------------------------
// Task input
// ---------------------------------------------------------------------------

// Checks the fields the runtime reads. n8n made the file, so the check finds
// a version mismatch, not an attack.
function checkTaskInput(input) {
	const version = isRecord(input) ? input.version : undefined;
	if (version !== CONTRACT_VERSION) {
		throw new Error(
			`Invalid task input: unsupported version ${JSON.stringify(version)}, expected version ${CONTRACT_VERSION}`,
		);
	}
	const problems = [];
	if (input.language !== "javascript") problems.push("language: expected javascript");
	if (typeof input.code !== "string" || input.code === "") problems.push("code: expected text");
	if (!NODE_MODES.includes(input.nodeMode)) problems.push(`nodeMode: expected one of ${NODE_MODES.join(", ")}`);
	if (typeof input.continueOnFail !== "boolean") problems.push("continueOnFail: expected a boolean");
	if (input.chunk !== undefined) {
		const isIndex = (value) => Number.isSafeInteger(value) && value >= 0;
		if (!isRecord(input.chunk) || !isIndex(input.chunk.startIndex) || !isIndex(input.chunk.count)) {
			problems.push("chunk: expected startIndex and count");
		} else if (input.nodeMode !== "runOnceForEachItem") {
			problems.push("chunk: only allowed in the runOnceForEachItem mode");
		}
	}
	if (input.additionalProperties !== undefined && !isRecord(input.additionalProperties)) {
		problems.push("additionalProperties: expected an object");
	}
	const data = input.data;
	if (!isRecord(data)) {
		problems.push("data: expected an object");
	} else {
		for (const key of ["workflow", "inputData", "node", "runExecutionData", "additionalData", "envProviderState"]) {
			if (!isRecord(data[key])) problems.push(`data.${key}: expected an object`);
		}
	}
	if (problems.length > 0) throw new Error(`Invalid task input: ${problems.join("; ")}`);
	return input;
}

// ---------------------------------------------------------------------------
// Console
// ---------------------------------------------------------------------------

const CONSOLE_METHODS = [
	"log", "warn", "error", "info", "debug", "trace", "dir", "time", "timeEnd", "timeLog", "assert", "clear",
	"count", "countReset", "group", "groupEnd", "groupCollapsed", "table", "dirxml", "profile", "profileEnd",
	"timeStamp",
];

// Copies the text. V8 keeps the full source text alive while a slice of it
// exists.
const detach = (text) => Buffer.from(text, "utf16le").toString("utf16le");

function formatConsoleArgument(argument, maxLength) {
	if (typeof argument === "object" && argument !== null && "__isExecutionContext" in argument) {
		return "[[ExecutionContext]]";
	}
	if (typeof argument === "string") return detach(`'${argument.slice(0, maxLength)}'`);
	// A value with no JSON text, such as undefined or a function, shows as null.
	return jsonStringify(argument, { replaceCircularRefs: true }) ?? "null";
}

function cutText(text, maxLength) {
	const lastCode = text.charCodeAt(maxLength - 1);
	// Keep a surrogate pair whole.
	const end = lastCode >= 0xd800 && lastCode <= 0xdbff ? maxLength - 1 : maxLength;
	return detach(`${text.slice(0, end)}${CUT_MARKER}`);
}

function formatConsoleCall(args) {
	const formatted = [];
	let remaining = MAX_CONSOLE_ENTRY_LENGTH;
	for (const argument of args) {
		if (remaining === 0) {
			formatted.push(CUT_MARKER);
			break;
		}
		const text = formatConsoleArgument(argument, remaining);
		if (text.length > remaining) {
			formatted.push(cutText(text, remaining));
			break;
		}
		formatted.push(text);
		remaining -= text.length;
	}
	return formatted;
}

// Makes the console of one task. Only log records; the other methods exist so
// that a call does not throw.
function createTaskConsole() {
	const entries = [];
	let truncated = false;
	const taskConsole = {};
	for (const name of CONSOLE_METHODS) taskConsole[name] = () => {};
	taskConsole.log = (...args) => {
		if (entries.length >= MAX_CONSOLE_ENTRIES) {
			truncated = true;
			return;
		}
		// Take the place before the format: a getter in user code can log too.
		const slot = entries.push([]) - 1;
		try {
			entries[slot] = formatConsoleCall(args);
		} catch (error) {
			entries.splice(slot, 1);
			throw error;
		}
	};
	return {
		console: taskConsole,
		output: () => (truncated ? { entries: [...entries], truncated } : { entries: [...entries] }),
	};
}

// ---------------------------------------------------------------------------
// Workflow data
// ---------------------------------------------------------------------------

// The Code node reads no node type, and the sandbox has none.
const noNodeTypes = {
	getByName: () => undefined,
	getByNameAndVersion: () => undefined,
	getKnownTypes: () => ({}),
};

function withResumeToken(url, token) {
	const parsed = new URL(url);
	parsed.searchParams.set("signature", token);
	return parsed.toString();
}

function additionalKeys({ additionalData, mode, runExecutionData }) {
	const executionId = additionalData.executionId ?? "__UNKNOWN__";
	let resumeUrl = `${additionalData.webhookWaitingBaseUrl}/${executionId}`;
	let resumeFormUrl = `${additionalData.formWaitingBaseUrl}/${executionId}`;
	if (runExecutionData.resumeToken) {
		resumeUrl = withResumeToken(resumeUrl, runExecutionData.resumeToken);
		resumeFormUrl = withResumeToken(resumeFormUrl, runExecutionData.resumeToken);
	}
	return {
		$execution: { id: executionId, mode: mode === "manual" ? "test" : "production", resumeUrl, resumeFormUrl },
		$evaluation: additionalData.evaluationRunId ? { runId: additionalData.evaluationRunId } : undefined,
		$vars: additionalData.variables,
		$secrets: undefined,
		// Old names that existing Code nodes use.
		$executionId: executionId,
		$resumeWebhookUrl: resumeUrl,
	};
}

// Returns the input items of the task and a function that makes the globals
// that read workflow data, such as $json and $('Node'), for one item.
function createTaskData({ data, chunk }) {
	const inputItems = data.inputData.main?.[0] ?? [];
	// A chunk holds only its own items. The indexes of the items stay the
	// indexes of the full input.
	const items = chunk ? Array.from({ length: chunk.startIndex }).concat(inputItems) : inputItems;
	const workflow = new Workflow({ ...data.workflow, nodeTypes: noNodeTypes });
	const executeData = {
		data: { ...data.inputData, main: [items] },
		node: data.node,
		source: data.connectionInputSource,
	};
	const builtIns = (itemIndex) => ({
		...new WorkflowDataProxy(
			workflow,
			data.runExecutionData,
			data.runIndex,
			itemIndex,
			data.activeNodeName,
			items,
			data.siblingParameters,
			data.mode,
			additionalKeys(data),
			executeData,
			data.defaultReturnRunIndex,
			data.selfData,
			data.contextNodeName,
			data.envProviderState,
		).getDataProxy({ throwOnMissingExecutionData: false }),
		$getWorkflowStaticData: (type) => workflow.getStaticData(type, data.node),
	});
	return { items, builtIns };
}

// ---------------------------------------------------------------------------
// User code
// ---------------------------------------------------------------------------

// A new context has no Node.js globals. These are the ones user code can use.
const nativeGlobals = () => ({
	Buffer, setTimeout, setInterval, setImmediate, clearTimeout, clearInterval, clearImmediate, btoa, atob,
	TextDecoder, TextDecoderStream, TextEncoder, TextEncoderStream, FormData,
});

function createTaskContext(globals) {
	return vm.createContext({ __isExecutionContext: true, ...nativeGlobals(), ...globals });
}

// Runs user code as the body of an async function.
async function runInTaskContext(code, context) {
	// One line before the code, so the line numbers of an error are the line
	// numbers of the user code.
	const source = [
		"globalThis.global = globalThis",
		"var module = { exports: {} }",
		`module.exports = async function VmCodeWrapper() {${code}\n}()`,
	].join("; ");
	return await vm.runInContext(source, context);
}

const STACK_HEADER = /^(?<type>\S.*?): (?<details>.+)$/;
const STACK_FRAME = /^\s+at\s/;
const SOURCE_CARET = /^\s*\^+\s*$/;
const USER_FRAME = /\(evalmachine\.<anonymous>:\d+:\d+\)/;
const USER_LINE = /evalmachine\.<anonymous>:(\d+):/;

// Returns the "<error type>: <message>" row of a stack. The stack of a syntax
// error starts with an excerpt of the source, which ends with a row of carets.
function stackHeader(rows) {
	const firstFrame = rows.findIndex((row) => STACK_FRAME.test(row));
	const head = firstFrame === -1 ? rows : rows.slice(0, firstFrame);
	let excerptEnd = 0;
	head.forEach((row, index) => {
		if (SOURCE_CARET.test(row)) excerptEnd = index + 1;
	});
	return head.slice(excerptEnd).find((row) => STACK_HEADER.test(row));
}

// Returns the line of the user code: from the first frame of a user function,
// else from the frame of the wrapper.
function userLineNumber(rows) {
	const row =
		rows.find((candidate) => USER_FRAME.test(candidate) && !candidate.includes("VmCodeWrapper")) ??
		rows.find((candidate) => candidate.includes("VmCodeWrapper") && candidate.includes("evalmachine.<anonymous>"));
	const match = row?.match(USER_LINE);
	return match ? Number(match[1]) : undefined;
}

function userErrorFromStack(message, stack) {
	const rows = (stack ?? "").split(/\r?\n/);
	const lineNumber = userLineNumber(rows);
	const groups = stackHeader(rows)?.match(STACK_HEADER)?.groups;
	const details = groups?.details.trim() || message || "Unknown error";
	// The type "Error" tells the user nothing.
	const description = groups && groups.type.toLowerCase() !== "error" ? groups.type : null;
	const where = lineNumber === undefined ? "" : `[line ${lineNumber}]`;
	return { message: `${details} ${where}`.trim(), description, stack, lineNumber };
}

// Converts what user code threw to the user error of the contract, in the
// shape the n8n task runner sends.
function toUserError(thrown) {
	// An error of this process, for example from $('Node'), stays as it is, so
	// the result file holds its JSON. An error of user code comes from the
	// task context, so it is not an Error here.
	if (thrown instanceof Error) {
		Object.defineProperties(thrown, {
			message: { value: thrown.message, enumerable: true, configurable: true },
			stack: { value: thrown.stack, enumerable: true, configurable: true },
		});
		return thrown;
	}
	// Read the values, not the keys: a proxy can have values without keys.
	const message = typeof thrown === "object" && thrown !== null ? Reflect.get(thrown, "message") : undefined;
	if (typeof message === "string") {
		const stack = Reflect.get(Object(thrown), "stack");
		return userErrorFromStack(message, typeof stack === "string" ? stack : undefined);
	}
	return userErrorFromStack(JSON.stringify(thrown) ?? "");
}

const isObjectLike = (value) => (typeof value === "object" && value !== null) || typeof value === "function";

// Makes the output item of one input item, as the n8n task runner does.
function toOutputItem(result, itemIndex) {
	const pairedItem = { item: itemIndex };
	if (!isObjectLike(result)) return { json: result, pairedItem };
	let json = result;
	if ("json" in result) json = result.json;
	else if ("binary" in result) json = result.json ?? {};
	return result.binary ? { json, pairedItem, binary: result.binary } : { json, pairedItem };
}

async function runOnceForAllItems(input, taskData, taskConsole) {
	const context = createTaskContext({
		console: taskConsole,
		...taskData.builtIns(input.data.itemIndex),
		items: taskData.items,
		...input.additionalProperties,
	});
	try {
		const result = await runInTaskContext(input.code, context);
		return { ok: true, result: result === null ? [] : result };
	} catch (thrown) {
		const error = toUserError(thrown);
		if (!input.continueOnFail) return { ok: false, error };
		return { ok: true, result: [{ json: { error: error.message } }] };
	}
}

async function runOnceForEachItem(input, taskData, taskConsole) {
	const { items } = taskData;
	const start = input.chunk?.startIndex ?? 0;
	const end = input.chunk ? start + input.chunk.count : items.length;
	const context = createTaskContext({ console: taskConsole, ...input.additionalProperties });
	const outputItems = [];
	for (let index = start; index < end; index++) {
		Object.assign(context, taskData.builtIns(index), { item: items[index] });
		try {
			const result = await runInTaskContext(input.code, context);
			if (result) outputItems.push(toOutputItem(result, index));
		} catch (thrown) {
			const error = toUserError(thrown);
			if (!input.continueOnFail) return { ok: false, error };
			outputItems.push({ json: { error: error.message }, pairedItem: { item: index } });
		}
	}
	return { ok: true, result: outputItems };
}

async function runCode(input, taskConsole) {
	const taskData = createTaskData(input);
	return input.nodeMode === "runOnceForAllItems"
		? await runOnceForAllItems(input, taskData, taskConsole)
		: await runOnceForEachItem(input, taskData, taskConsole);
}

// ---------------------------------------------------------------------------
// Result file
// ---------------------------------------------------------------------------

const isOptionalInteger = (value) => value === undefined || Number.isSafeInteger(value);

// Checks the fields of a user error that n8n reads.
function isUserError(value) {
	return (
		isRecord(value) &&
		typeof value.message === "string" &&
		(value.description === undefined || value.description === null || typeof value.description === "string") &&
		(value.stack === undefined || typeof value.stack === "string") &&
		isOptionalInteger(value.lineNumber) &&
		isOptionalInteger(value.itemIndex) &&
		(value.context === undefined || isRecord(value.context))
	);
}

// Returns the error as JSON holds it, for example through the toJSON of an
// n8n error.
function toPlainError(error) {
	const plain = JSON.parse(JSON.stringify(error));
	return isUserError(plain) ? plain : { message: messageOf(error) };
}

function errorResult(error, consoleOutput) {
	const content = JSON.stringify({ version: CONTRACT_VERSION, status: "error", error, console: consoleOutput });
	return { content, error };
}

function resultFile(outcome, consoleOutput) {
	try {
		if (!outcome.ok) return errorResult(toPlainError(outcome.error), consoleOutput);
		const content = JSON.stringify({
			version: CONTRACT_VERSION,
			status: "success",
			result: outcome.result,
			console: consoleOutput,
		});
		return { content };
	} catch (error) {
		// The result holds a value that JSON cannot hold, for example a
		// circular object or a BigInt.
		return errorResult({ message: messageOf(error) }, consoleOutput);
	}
}

// Runs the task in the directory. Returns the user error, if there is one.
async function runTask(directory) {
	const text = await fs.readFile(path.join(directory, "in", "task.json"), "utf8");
	const input = checkTaskInput(JSON.parse(text));
	const taskConsole = createTaskConsole();
	const outcome = await runCode(input, taskConsole.console);
	const { content, error } = resultFile(outcome, taskConsole.output());
	await fs.writeFile(path.join(directory, "out", "result.json"), content, { mode: 0o600 });
	return error;
}

// ---------------------------------------------------------------------------
// Control protocol
// ---------------------------------------------------------------------------

function parseStartMessage(line) {
	let message;
	try {
		message = JSON.parse(line);
	} catch {
		return undefined;
	}
	const isStart =
		isRecord(message) && message.type === "start" && typeof message.taskId === "string" && typeof message.dir === "string";
	return isStart ? message : undefined;
}

const cutField = (text) => (text.length > MAX_CONTROL_ERROR_FIELD_LENGTH ? text.slice(0, MAX_CONTROL_ERROR_FIELD_LENGTH) : text);

// An error that is too large keeps only its main fields, cut to fit. The
// result file keeps the full error.
function serializeMessage(message) {
	const line = `${JSON.stringify(message)}\n`;
	if (message.type !== "error" || Buffer.byteLength(line) <= MAX_CONTROL_MESSAGE_BYTES) return line;
	const { message: text, description, lineNumber, itemIndex } = message.error;
	const error = {
		message: cutField(text),
		description: typeof description === "string" ? cutField(description) : description,
		lineNumber,
		itemIndex,
	};
	return `${JSON.stringify({ ...message, error })}\n`;
}

// Serves the control connection. Each task ends with one "done" or "error".
// The runtime cannot stop a task, so it does not answer a "cancel": the code
// daemon then stops the runtime.
function serveTasks(control) {
	const send = (message) => control.write(serializeMessage(message));
	const start = async ({ taskId, dir }) => {
		try {
			const error = await runTask(dir);
			send(error ? { type: "error", taskId, error } : { type: "done", taskId });
		} catch (error) {
			// The task could not run, for example because its input is not valid.
			send({ type: "error", taskId, error: { message: messageOf(error) } });
		}
	};
	let partialLine = "";
	control.setEncoding("utf8");
	control.on("data", (chunk) => {
		const lines = `${partialLine}${chunk}`.split("\n");
		partialLine = lines.pop() ?? "";
		for (const line of lines) {
			const message = parseStartMessage(line);
			if (message) void start(message);
		}
	});
	send({ type: "ready" });
}

function main() {
	const control = new net.Socket({ fd: CONTROL_FD, readable: true, writable: true });
	// Without the daemon no result can reach n8n.
	control.once("close", () => process.exit(0));
	control.once("error", () => process.exit(1));
	// A throw or a rejection in user code, for example in a timer, must not
	// stop the process and its other tasks. The error can hold user data, so
	// the runtime does not log it.
	process.on("uncaughtException", () => {});
	process.on("unhandledRejection", () => {});
	serveTasks(control);
}

if (require.main === module) main();

module.exports = { checkTaskInput, createTaskConsole, runCode, resultFile, serializeMessage, serveTasks, toUserError };
