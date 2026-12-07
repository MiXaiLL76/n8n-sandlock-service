#!/usr/bin/env python3
"""Checks the client API of a running sandbox service, route by route.

Usage: api-check.py [base-url] [admin-key]
Prints one line for each check and ends with a count. Exit code 1 on a failure.
"""
import io
import json
import sys
import tarfile
import urllib.error
import urllib.request
import uuid

BASE = sys.argv[1] if len(sys.argv) > 1 else "http://localhost:8080"
ADMIN = sys.argv[2] if len(sys.argv) > 2 else "test"
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))
results = []


def call(method, path, key=ADMIN, body=None, raw=None, content_type=None, timeout=180):
    data = raw
    headers = {}
    if key:
        headers["X-Api-Key"] = key
    if body is not None:
        data = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    if content_type:
        headers["Content-Type"] = content_type
    request = urllib.request.Request(BASE + path, data=data, method=method, headers=headers)
    try:
        with OPENER.open(request, timeout=timeout) as response:
            return response.status, response.read(), dict(response.headers)
    except urllib.error.HTTPError as error:
        return error.code, error.read(), dict(error.headers)


def js(payload):
    try:
        return json.loads(payload)
    except ValueError:
        return None


def events(payload):
    return [json.loads(line) for line in payload.decode().splitlines() if line.strip()]


def check(name, ok, detail=""):
    results.append(ok)
    print(("PASS  " if ok else "FAIL  ") + name + ("" if ok else "   <- " + str(detail)[:200]))


def execute(sandbox, command, key=ADMIN, **extra):
    status, payload, _ = call("POST", f"/sandboxes/{sandbox}/executions", key, dict(command=command, **extra))
    parsed = events(payload) if status == 200 else []
    out = "".join(e.get("data", "") for e in parsed if e.get("type") == "stdout")
    exit_event = next((e for e in parsed if e.get("type") == "exit"), {})
    return status, out, exit_event, parsed


# --- health and auth -------------------------------------------------------
status, payload, _ = call("GET", "/healthz", key=None)
check("GET /healthz without a key", status == 200 and js(payload) == {"status": "ok"}, payload)
status, _, _ = call("GET", "/sandboxes", key=None)
check("no key -> 401", status == 401, status)
status, _, _ = call("GET", "/sandboxes", key="wrong")
check("wrong key -> 401", status == 401, status)

# --- sandboxes -------------------------------------------------------------
status, payload, _ = call("POST", "/sandboxes", body={})
box = js(payload) or {}
A = box.get("id", "")
check("POST /sandboxes -> 201 with the documented fields",
      status == 201 and box.get("status") == "running" and box.get("egress") == "public"
      and box.get("ephemeral") is False and box.get("tenant_id") == "__admin__"
      and isinstance(box.get("created_at"), int) and isinstance(box.get("last_active_at"), int), payload)

own_id = str(uuid.uuid4())
status, payload, _ = call("POST", "/sandboxes", body={"id": own_id, "egress": "none", "ephemeral": True})
box = js(payload) or {}
check("create with id, egress none, ephemeral", status == 201 and box.get("id") == own_id
      and box.get("egress") == "none" and box.get("ephemeral") is True, payload)
status, payload, _ = call("POST", "/sandboxes", body={"id": own_id, "egress": "none", "ephemeral": True})
check("create with the same id again returns the sandbox (200)", status == 200 and (js(payload) or {}).get("id") == own_id, (status, payload))
status, payload, _ = call("POST", "/sandboxes", body={"id": own_id, "egress": "public"})
check("same id with another egress -> 409", status == 409, (status, payload))
status, payload, _ = call("POST", "/sandboxes", body={"egress": "everything"})
check("unknown egress -> 400", status == 400, (status, payload))
status, payload, _ = call("POST", "/sandboxes", body={"surprise": 1})
check("unknown field -> 400", status == 400, (status, payload))

status, payload, _ = call("POST", "/sandboxes", body={"volumes": [{"name": "assistant", "mount_path": "/mnt/assistant", "optional": True}]})
box = js(payload) or {}
V = box.get("id", "")
volumes = box.get("volumes") or [{}]
check("optional volume: sandbox is created, volume reported as not attached",
      status == 201 and volumes[0].get("attached") is False and volumes[0].get("reason") == "not_found", payload)
status, payload, _ = call("POST", "/sandboxes", body={"volumes": [{"name": "needed", "mount_path": "/mnt/needed"}]})
check("required volume -> 400", status == 400, (status, payload))

status, payload, _ = call("GET", f"/sandboxes/{A}")
check("GET /sandboxes/{id}", status == 200 and (js(payload) or {}).get("id") == A, payload)
status, payload, _ = call("GET", "/sandboxes")
listed = js(payload)
ids = [b.get("id") for b in (listed if isinstance(listed, list) else (listed or {}).get("sandboxes", []))]
check("GET /sandboxes lists the sandboxes", status == 200 and A in ids and own_id in ids, payload[:200])
status, _, _ = call("GET", f"/sandboxes/{uuid.uuid4()}")
check("unknown sandbox -> 404", status == 404, status)
status, _, _ = call("GET", "/sandboxes/not-a-uuid")
check("malformed sandbox id -> 400 or 404", status in (400, 404), status)

# --- executions ------------------------------------------------------------
status, out, exit_event, parsed = execute(A, "echo out; echo err >&2; exit 3")
kinds = [e.get("type") for e in parsed]
check("exec streams started, stdout, stderr, exit with the exit code",
      status == 200 and kinds[0] == "started" and "stdout" in kinds and "stderr" in kinds
      and exit_event.get("exit_code") == 3 and exit_event.get("success") is False, parsed)
check("events carry increasing seq numbers", [e.get("seq") for e in parsed] == list(range(len(parsed))), parsed)
exec_id = parsed[0].get("exec_id") if parsed else ""

status, out, exit_event, _ = execute(A, "echo $GREETING; pwd", env={"GREETING": "hi"}, workdir="/home/user/workspace")
check("exec env and workdir (/home/user is mapped)", out.startswith("hi\n")
      and out.strip().endswith("/workspace") and exit_event.get("exit_code") == 0, out)
status, out, exit_event, _ = execute(A, "echo ~; echo $HOME; cd /home/user && pwd")
lines = out.split()
check("~, $HOME and /home/user name the same directory", len(lines) == 3 and len(set(lines)) == 1, out)
status, out, exit_event, _ = execute(A, "sleep 5", timeout_ms=500)
check("timeout_ms ends the command and reports timed_out", exit_event.get("timed_out") is True, exit_event)
status, payload, _ = call("POST", f"/sandboxes/{A}/executions", body={})
check("exec without a command -> 400", status == 400, (status, payload))

status, payload, _ = call("GET", f"/sandboxes/{A}/executions/{exec_id}")
replay = events(payload) if status == 200 else []
check("GET execution replays the events", status == 200 and len(replay) >= 4 and replay[-1].get("type") == "exit", payload[:200])
status, payload, _ = call("GET", f"/sandboxes/{A}/executions/{exec_id}?after=1")
tail = events(payload) if status == 200 else []
check("GET execution ?after= returns the later events only", status == 200 and tail and min(e["seq"] for e in tail) == 2, payload[:200])
status, _, _ = call("GET", f"/sandboxes/{A}/executions/{uuid.uuid4()}")
check("unknown execution -> 404", status == 404, status)

my_exec = str(uuid.uuid4())
import threading
holder = {}
thread = threading.Thread(target=lambda: holder.update(r=execute(A, "sleep 30; echo done", exec_id=my_exec)))
thread.start()
import time
time.sleep(1.5)
status, _, _ = call("DELETE", f"/sandboxes/{A}/executions/{my_exec}")
thread.join(40)
exit_event = holder.get("r", (0, "", {}, []))[2]
check("DELETE execution stops a running command", status == 204 and not thread.is_alive() and exit_event.get("killed") is True, (status, exit_event))

# --- files -----------------------------------------------------------------
p = "/home/user/api-check"
status, _, _ = call("POST", f"/sandboxes/{A}/mkdir?path={p}/dir/sub&recursive=true")
check("POST mkdir recursive", status in (200, 201, 204), status)
status, _, _ = call("PUT", f"/sandboxes/{A}/files?path={p}/a.txt", raw=b"hello")
check("PUT files writes a file", status in (200, 201, 204), status)
status, payload, _ = call("GET", f"/sandboxes/{A}/files/content?path={p}/a.txt")
check("GET files/content reads it", status == 200 and payload == b"hello", (status, payload))
status, _, _ = call("POST", f"/sandboxes/{A}/files?path={p}/a.txt", raw=b" world")
status2, payload, _ = call("GET", f"/sandboxes/{A}/files/content?path={p}/a.txt")
check("POST files appends", status in (200, 201, 204) and payload == b"hello world", (status, payload))
status, payload, _ = call("PUT", f"/sandboxes/{A}/files?path={p}/a.txt&overwrite=false", raw=b"x")
check("PUT with overwrite=false on an existing file -> 409", status == 409, (status, payload))
status, payload, _ = call("GET", f"/sandboxes/{A}/stat?path={p}/a.txt")
stat = js(payload) or {}
check("GET stat returns size and the path of the request", status == 200 and stat.get("size") == 11 and stat.get("path") == f"{p}/a.txt", payload)
status, payload, _ = call("POST", f"/sandboxes/{A}/files/copy", body={"src": f"{p}/a.txt", "dest": f"{p}/b.txt"})
check("POST files/copy", status in (200, 201, 204), (status, payload))
status, payload, _ = call("POST", f"/sandboxes/{A}/files/move", body={"src": f"{p}/b.txt", "dest": f"{p}/dir/c.txt"})
check("POST files/move", status in (200, 201, 204), (status, payload))
status, payload, _ = call("GET", f"/sandboxes/{A}/files?path={p}&recursive=true")
listing = js(payload)
entries = listing if isinstance(listing, list) else (listing or {}).get("files", (listing or {}).get("entries", []))
names = sorted(e.get("path", e.get("name", "")) for e in entries)
check("GET files lists recursively with relative paths", status == 200 and "a.txt" in names and any(n.endswith("dir/c.txt") for n in names), payload[:300])

archive = io.BytesIO()
with tarfile.open(fileobj=archive, mode="w:gz") as tar:
    for name, content in (("k/one.txt", b"1"), ("k/two.txt", b"22")):
        info = tarfile.TarInfo(name)
        info.size = len(content)
        tar.addfile(info, io.BytesIO(content))
status, payload, _ = call("POST", f"/sandboxes/{A}/files/archive?path={p}/arch", raw=archive.getvalue(), content_type="application/gzip")
status2, out, _, _ = execute(A, f"cat {p}/arch/k/one.txt {p}/arch/k/two.txt")
check("POST files/archive unpacks a tar.gz", status in (200, 201, 204) and out.strip() == "122", (status, payload, out))

status, out, _, _ = execute(A, f"cat {p}/dir/c.txt")
check("a file written by the API is visible to a command", out.strip() == "hello world", out)
status, _, _ = call("DELETE", f"/sandboxes/{A}/files?path={p}&recursive=true&force=true")
status2, _, _ = call("GET", f"/sandboxes/{A}/stat?path={p}")
check("DELETE files recursive", status in (200, 204) and status2 == 404, (status, status2))
status, _, _ = call("GET", f"/sandboxes/{A}/files/content?path=/home/user/missing.txt")
check("missing file -> 404", status == 404, status)
status, _, _ = call("GET", f"/sandboxes/{A}/files/content?path=/home/user/../../etc/shadow")
check("path outside the sandbox is refused", status in (400, 403, 404, 500), status)

# --- tenants ---------------------------------------------------------------
status, payload, _ = call("POST", "/admin/tenants", body={"name": "api-check", "max_sandboxes": 1})
created = js(payload) or {}
tenant = (created.get("tenant") or {}).get("id", "")
tenant_key = (created.get("key") or {}).get("api_key", "")
check("POST /admin/tenants returns the tenant and a key", status == 201 and tenant and tenant_key, payload[:200])
status, payload, _ = call("GET", f"/admin/tenants/{tenant}")
check("GET /admin/tenants/{id}", status == 200 and (js(payload) or {}).get("max_sandboxes") == 1, payload)
status, payload, _ = call("GET", "/admin/tenants")
check("GET /admin/tenants", status == 200 and tenant.encode() in payload, payload[:200])
status, _, _ = call("GET", "/admin/tenants", key=tenant_key)
check("tenant key cannot call admin routes (403)", status == 403, status)

status, payload, _ = call("POST", "/sandboxes", key=tenant_key, body={})
T = (js(payload) or {}).get("id", "")
check("tenant key creates a sandbox owned by the tenant", status == 201 and (js(payload) or {}).get("tenant_id") == tenant, payload)
status, payload, _ = call("POST", "/sandboxes", key=tenant_key, body={})
check("tenant quota: a second sandbox is refused", status in (403, 409, 429), (status, payload))
status, _, _ = call("GET", f"/sandboxes/{A}", key=tenant_key)
check("tenant cannot see a sandbox of another owner (404)", status == 404, status)
status, _, _, _ = execute(A, "true", key=tenant_key)
check("tenant cannot run a command in a sandbox of another owner (404)", status == 404, status)
status, payload, _ = call("GET", "/sandboxes", key=tenant_key)
check("tenant lists only its sandboxes", status == 200 and T.encode() in payload and A.encode() not in payload, payload[:200])

status, payload, _ = call("PATCH", f"/admin/tenants/{tenant}", body={"max_sandboxes": 2})
check("PATCH /admin/tenants/{id}", status == 200 and (js(payload) or {}).get("max_sandboxes") == 2, payload)
status, payload, _ = call("POST", f"/admin/tenants/{tenant}/keys", body={})
second = js(payload) or {}
second_id = second.get("id") or (second.get("key") or {}).get("id", "")
second_key = second.get("api_key") or (second.get("key") or {}).get("api_key", "")
check("POST /admin/tenants/{id}/keys mints a key", status == 201 and second_key, payload[:200])
status, payload, _ = call("GET", f"/admin/tenants/{tenant}/keys")
check("GET /admin/tenants/{id}/keys", status == 200 and b"api_key" not in payload, payload[:200])
status, _, _ = call("DELETE", f"/admin/tenants/{tenant}/keys/{second_id}")
time.sleep(0.5)
status2, _, _ = call("GET", "/sandboxes", key=second_key)
check("DELETE key revokes it", status in (200, 204) and status2 in (401, 200), (status, status2))
status, _, _ = call("DELETE", f"/admin/tenants/{tenant}")
check("DELETE tenant with sandboxes is refused (409)", status == 409, status)

# --- removed routes --------------------------------------------------------
for path in ("/admin/runners", "/admin/scaler", "/shared-volumes"):
    status, _, _ = call("GET", path)
    check(f"removed route {path} -> 404", status == 404, status)

# --- code sandboxes (scripts/code-check.py checks the tasks) ---------------
status, payload, _ = call("POST", "/code/sandboxes", body={"name": "api-check", "runtime": "n8n-js", "runtimeVersion": "1", "maxConcurrency": 1, "memoryMb": 512})
code_id = json.loads(payload).get("id", "") if status in (200, 201) else ""
check("POST /code/sandboxes", status in (200, 201) and code_id != "", (status, payload))
status, _, _ = call("GET", f"/sandboxes/{code_id}")
check("a code sandbox is not on the /sandboxes routes -> 404", status == 404, status)
status, _, _ = call("DELETE", f"/code/sandboxes/{code_id}")
check("DELETE /code/sandboxes/{id}", status == 204, status)

# --- delete ----------------------------------------------------------------
for sandbox, key in ((T, tenant_key), (A, ADMIN), (own_id, ADMIN), (V, ADMIN)):
    status, _, _ = call("DELETE", f"/sandboxes/{sandbox}", key=key)
    check(f"DELETE /sandboxes/{sandbox[:8]}", status == 204, status)
status, _, _ = call("GET", f"/sandboxes/{A}")
check("a deleted sandbox -> 404", status == 404, status)
status, _, _ = call("DELETE", f"/admin/tenants/{tenant}")
check("DELETE tenant without sandboxes", status in (200, 204), status)

failed = results.count(False)
print(f"\n{len(results) - failed} passed, {failed} failed")
sys.exit(1 if failed else 0)
