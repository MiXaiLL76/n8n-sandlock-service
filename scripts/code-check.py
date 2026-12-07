#!/usr/bin/env python3
"""Checks the code sandbox routes against a live service.

Usage: code-check.py <base URL> <API key> [memoryMb]

It sends tasks in the format of version 1 of @n8n/code-task-contract and
prints one line for each check. Exit status 1 when a check fails.
"""
import json
import sys
import time
import urllib.error
import urllib.request
import uuid

BASE = sys.argv[1].rstrip("/")
KEY = sys.argv[2]
MEMORY_MB = int(sys.argv[3]) if len(sys.argv) > 3 else 512
failed = 0


def check(name, ok, detail=""):
    global failed
    if not ok:
        failed += 1
    print(("PASS " if ok else "FAIL ") + name + (" :: " + str(detail)[:600] if detail and not ok else ""))


def call(method, path, body=None, headers=None, timeout=120):
    request = urllib.request.Request(BASE + path, data=body, method=method)
    request.add_header("X-Api-Key", KEY)
    for name, value in (headers or {}).items():
        request.add_header(name, value)
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            return response.status, response.read()
    except urllib.error.HTTPError as error:
        return error.code, error.read()


def task_input(code, node_mode="runOnceForAllItems", items=None, continue_on_fail=False):
    items = items if items is not None else [{"json": {"a": 1}}, {"json": {"a": 2}}]
    trigger = {"id": "1", "name": "Trigger", "type": "n8n-nodes-base.manualTrigger", "typeVersion": 1,
               "position": [0, 0], "parameters": {}}
    node = {"id": "2", "name": "Code", "type": "n8n-nodes-base.code", "typeVersion": 2,
            "position": [200, 0], "parameters": {"jsCode": code, "mode": node_mode}}
    return {
        "version": 1,
        "taskId": "contract-" + uuid.uuid4().hex,
        "language": "javascript",
        "code": code,
        "nodeMode": node_mode,
        "continueOnFail": continue_on_fail,
        "data": {
            "workflow": {
                "id": "w1", "name": "Check", "active": False, "nodes": [trigger, node],
                "connections": {"Trigger": {"main": [[{"node": "Code", "type": "main", "index": 0}]]}},
                "settings": {}, "staticData": {}, "pinData": {},
            },
            "inputData": {"main": [items]},
            "connectionInputSource": {"main": [{"previousNode": "Trigger"}]},
            "node": node,
            "runExecutionData": {
                "startData": {},
                "resultData": {"runData": {"Trigger": [{
                    "startTime": 1, "executionTime": 1, "executionIndex": 0, "source": [],
                    "data": {"main": [items]},
                }]}},
                "executionData": {"contextData": {}, "nodeExecutionStack": [], "metadata": {},
                                  "waitingExecution": {}, "waitingExecutionSource": {}},
            },
            "runIndex": 0, "itemIndex": 0, "activeNodeName": "Code", "siblingParameters": {},
            "mode": "manual",
            "envProviderState": {"isProcessAvailable": True, "isEnvAccessBlocked": False, "env": {}},
            "defaultReturnRunIndex": -1, "selfData": {}, "contextNodeName": "Code",
            "additionalData": {
                "executionId": "42", "restApiUrl": "http://n8n/rest", "instanceBaseUrl": "http://n8n/",
                "formWaitingBaseUrl": "http://n8n/form-waiting", "webhookBaseUrl": "http://n8n/webhook",
                "webhookWaitingBaseUrl": "http://n8n/webhook-waiting",
                "webhookTestBaseUrl": "http://n8n/webhook-test", "variables": {"region": "eu"},
            },
        },
    }


def run_task(sandbox_id, task, timeout_ms=30000, task_id=None, raw_input=None):
    task_id = task_id or "t_" + uuid.uuid4().hex[:12]
    boundary = "----check" + uuid.uuid4().hex
    content = raw_input if raw_input is not None else json.dumps(task).encode()
    spec = json.dumps({"taskId": task_id, "timeoutMs": timeout_ms}).encode()
    body = b"".join([
        b"--" + boundary.encode() + b"\r\n",
        b'Content-Disposition: form-data; name="spec"\r\nContent-Type: application/json\r\n\r\n', spec, b"\r\n",
        b"--" + boundary.encode() + b"\r\n",
        b'Content-Disposition: form-data; name="input"; filename="task.json"\r\n',
        b"Content-Type: application/json\r\n\r\n", content, b"\r\n",
        b"--" + boundary.encode() + b"--\r\n",
    ])
    started = time.time()
    status, raw = call("POST", f"/code/sandboxes/{sandbox_id}/tasks", body,
                       {"Content-Type": "multipart/form-data; boundary=" + boundary})
    events = []
    for line in raw.decode(errors="replace").splitlines():
        try:
            events.append(json.loads(line))
        except ValueError:
            events.append({"raw": line})
    return status, events, time.time() - started


def create(name, runtime="n8n-js", memory=MEMORY_MB, concurrency=2):
    body = json.dumps({"name": name, "runtime": runtime, "runtimeVersion": "3.4.3",
                       "maxConcurrency": concurrency, "memoryMb": memory}).encode()
    status, raw = call("POST", "/code/sandboxes", body, {"Content-Type": "application/json"})
    try:
        return status, json.loads(raw)
    except ValueError:
        return status, {"raw": raw.decode(errors="replace")}


name = "check-" + uuid.uuid4().hex[:8]
started = time.time()
status, sandbox = create(name)
check("create returns 201", status == 201 and sandbox.get("created") is True, (status, sandbox))
print("     create took %.2fs" % (time.time() - started))
sandbox_id = sandbox.get("id", "")

status, again = create(name)
check("create of the same name returns the same sandbox", status == 200 and again.get("id") == sandbox_id, (status, again))

status, other = create(name, memory=MEMORY_MB + 1)
check("create with other settings returns 409", status == 409, (status, other))

status, python = create(name + "-py", runtime="n8n-python")
check("n8n-python is refused with 502", status == 502, (status, python))

# 1. All items, built-ins, console.
code = ("console.log('hello', {x: 1}, 5);\n"
        "return $input.all().map((item) => ({json: {double: item.json.a * 2, first: $('Trigger').first().json.a,"
        " region: $vars.region, execution: $execution.id, mode: $execution.mode, node: $prevNode.name}}));")
status, events, seconds = run_task(sandbox_id, task_input(code))
done = events[-1] if events else {}
print("     first task took %.2fs (starts the daemon and the runtime)" % seconds)
check("task: accepted then done", status == 200 and events and events[0].get("type") == "accepted" and done.get("type") == "done", (status, events))
result = done.get("result") or {}
check("task: result file has version 1 and status success", result.get("version") == 1 and result.get("status") == "success", result)
expected = [{"json": {"double": 2, "first": 1, "region": "eu", "execution": "42", "mode": "test", "node": "Trigger"}},
            {"json": {"double": 4, "first": 1, "region": "eu", "execution": "42", "mode": "test", "node": "Trigger"}}]
check("task: built-ins give the workflow data", result.get("result") == expected, result.get("result"))
check("task: console entries", result.get("console") == {"entries": [["'hello'", '{"x":1}', "5"]]}, result.get("console"))

status, events, seconds = run_task(sandbox_id, task_input("return [{json: {ok: true}}];"))
print("     second task took %.2fs" % seconds)
check("second task is done", events and events[-1].get("type") == "done", events)

# 2. Each item.
status, events, _ = run_task(sandbox_id, task_input("return {json: {value: $json.a + 10, index: $itemIndex}};", "runOnceForEachItem"))
result = (events[-1].get("result") or {}) if events else {}
check("each item: one output item for each input item",
      result.get("result") == [{"json": {"value": 11, "index": 0}, "pairedItem": {"item": 0}},
                               {"json": {"value": 12, "index": 1}, "pairedItem": {"item": 1}}], result)

# 3. User error.
status, events, _ = run_task(sandbox_id, task_input("const a = 1;\nthrow new TypeError('broken thing');"))
last = events[-1] if events else {}
check("user error: error event with code user_error", last.get("type") == "error" and last.get("code") == "user_error", events)
user_error = last.get("userError") or {}
check("user error: message, type and line", user_error.get("message") == "broken thing [line 2]"
      and user_error.get("description") == "TypeError" and user_error.get("lineNumber") == 2, user_error)
check("user error: result file has status error", (last.get("result") or {}).get("status") == "error", last.get("result"))

status, events, _ = run_task(sandbox_id, task_input("throw new Error('soft');", continue_on_fail=True))
result = (events[-1].get("result") or {}) if events else {}
check("continue on fail: the error is an item", result.get("result") == [{"json": {"error": "soft [line 1]"}}], events)

# 4. Invalid input.
bad = task_input("return [];")
bad["version"] = 2
status, events, _ = run_task(sandbox_id, bad)
last = events[-1] if events else {}
check("version 2 input is a user_error that names the version",
      last.get("code") == "user_error" and "version" in json.dumps(last), events)

# 5. Confinement, from inside the task. The vm context is no boundary, so
# the task takes the real process object.
escape = "const p = this.constructor.constructor('return process')();\n"
probe = escape + (
    "const fs = p.getBuiltinModule('fs');\n"
    "const net = p.getBuiltinModule('net');\n"
    "const out = {};\n"
    "const tryRead = (file) => { try { fs.readFileSync(file); return 'read'; } catch (e) { return e.code; } };\n"
    "const tryList = (dir) => { try { fs.readdirSync(dir); return 'listed'; } catch (e) { return e.code; } };\n"
    "const tryWrite = (file) => { try { fs.writeFileSync(file, 'x'); return 'written'; } catch (e) { return e.code; } };\n"
    "out.database = tryRead('/var/lib/sandbox/api.db');\n"
    "out.dataDir = tryList('/var/lib/sandbox');\n"
    "out.sandboxes = tryList('/var/lib/sandbox/sandboxes');\n"
    "out.shadow = tryRead('/etc/shadow');\n"
    "out.runtimeWrite = tryWrite('/opt/sandbox/code-runtime/n8n-js/runtime.cjs');\n"
    "out.runtimeNew = tryWrite('/opt/sandbox/code-runtime/n8n-js/x.js');\n"
    "out.template = tryList('/opt/sandbox/template');\n"
    "out.shared = tryList('/shared');\n"
    "out.hostTmp = tryWrite('/tmp/x');\n"
    "out.ownTmp = tryWrite(p.env.TMPDIR + '/x');\n"
    "out.env = Object.keys(p.env).sort();\n"
    "out.cwd = p.cwd().replace(/[0-9a-f-]{36}/, '<id>');\n"
    "const connect = (host, port) => new Promise((resolve) => {\n"
    "  const s = net.connect({host, port, timeout: 3000});\n"
    "  s.on('connect', () => { s.destroy(); resolve('connected'); });\n"
    "  s.on('timeout', () => { s.destroy(); resolve('timeout'); });\n"
    "  s.on('error', (e) => resolve(e.code));\n"
    "});\n"
    "out.api = await connect('127.0.0.1', 8080);\n"
    "out.internet = await connect('1.1.1.1', 443);\n"
    "out.private = await connect('10.0.0.1', 80);\n"
    "let secrets = 0;\n"
    "for (const pid of fs.readdirSync('/proc').filter((n) => /^[0-9]+$/.test(n))) {\n"
    "  try { if (fs.readFileSync('/proc/' + pid + '/environ', 'utf8').includes('SANDBOX_API_KEYS')) secrets++; } catch {}\n"
    "}\n"
    "out.serviceSecrets = secrets;\n"
    "let token = 'none';\n"
    "for (const pid of fs.readdirSync('/proc').filter((n) => /^[0-9]+$/.test(n))) {\n"
    "  try { if (fs.readFileSync('/proc/' + pid + '/environ', 'utf8').includes('CODE_DAEMON_TOKEN')) token = 'visible'; } catch {}\n"
    "}\n"
    "out.daemonToken = token;\n"
    "return [{json: out}];\n")
status, events, _ = run_task(sandbox_id, task_input(probe))
result = (events[-1].get("result") or {}) if events else {}
seen = ((result.get("result") or [{}])[0] or {}).get("json", {}) if result.get("status") == "success" else {}
print("     probe:", json.dumps(seen, sort_keys=True))
check("probe ran", bool(seen), events)
for key in ["database", "dataDir", "sandboxes", "shadow", "template", "shared"]:
    check(f"confined: {key} is denied", seen.get(key) in ("EACCES", "EPERM", "ENOENT"), seen.get(key))
for key in ["runtimeWrite", "runtimeNew", "hostTmp"]:
    check(f"confined: {key} cannot be written", seen.get(key) in ("EACCES", "EPERM", "EROFS"), seen.get(key))
check("confined: own TMPDIR can be written", seen.get("ownTmp") == "written", seen.get("ownTmp"))
for key in ["api", "internet", "private"]:
    check(f"confined: no network to {key}", seen.get(key) not in ("connected", None), seen.get(key))
check("confined: the keys of the service are not visible", seen.get("serviceSecrets") == 0, seen.get("serviceSecrets"))
check("confined: the runtime has no daemon token in its environment", "CODE_DAEMON_TOKEN" not in seen.get("env", ["CODE_DAEMON_TOKEN"]), seen.get("env"))

# 6. Memory: a task that takes more than the limit ends, the service lives.
hog = "const chunks = []; for (let i = 0; i < 400; i++) chunks.push(Buffer.alloc(64 * 1024 * 1024, 1)); return [{json: {n: chunks.length}}];"
hog_name = name + "-hog"
status, hog_sandbox = create(hog_name)
status, events, seconds = run_task(hog_sandbox.get("id", ""), task_input(hog))
last = events[-1] if events else {}
check("memory: a task over the limit ends with an error", last.get("type") == "error" or status >= 500, (status, events))
print("     memory task: status %s, last event %s, %.1fs" % (status, json.dumps(last)[:200], seconds))
status, _ = call("GET", "/healthz")
check("memory: the service is healthy after it", status == 200, status)
call("DELETE", f"/code/sandboxes/{hog_sandbox.get('id', '')}")

# 7. Timeout: a loop that never ends.
loop_name = name + "-loop"
status, loop_sandbox = create(loop_name)
status, events, seconds = run_task(loop_sandbox.get("id", ""), task_input("while (true) {}"), timeout_ms=2000)
last = events[-1] if events else {}
check("timeout: an endless loop ends with code timeout", last.get("code") == "timeout", (status, events))
print("     timeout task took %.1fs" % seconds)
status, _ = call("DELETE", f"/code/sandboxes/{loop_sandbox.get('id', '')}")
check("timeout: the sandbox can be deleted", status == 204, status)

# 8. Delete.
status, _ = call("DELETE", f"/code/sandboxes/{sandbox_id}")
check("delete returns 204", status == 204, status)
status, events, _ = run_task(sandbox_id, task_input("return [];"))
check("task on a deleted sandbox returns 404", status == 404, (status, events))
status, _ = call("DELETE", f"/code/sandboxes/names/{name}")
check("delete by name of a deleted sandbox returns 404", status == 404, status)

print("\n%s" % ("ALL PASSED" if failed == 0 else "%d FAILED" % failed))
sys.exit(1 if failed else 0)
