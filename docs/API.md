# Sandbox Service API

All endpoints except `/healthz` and `/metrics` need the `X-Api-Key` header. `/metrics` is served only when `SANDBOX_API_METRICS_ENABLED=true`; `SANDBOX_API_METRICS_LISTEN_ADDR` can move it to a port of its own.

The limits (requests in progress, quotas, sizes, timeouts, idle windows) are in [limits.md](limits.md).

### API keys and tenants

There are three key classes. The service checks a key against them in this order:

| Class | Source | Access |
| --- | --- | --- |
| Admin | `SANDBOX_API_KEYS` | Every route and every sandbox. A sandbox that an admin key creates is owned by `__admin__`. |
| Provisioner | `SANDBOX_API_PROVISIONER_KEYS` | `POST /admin/tenants`, `PATCH /admin/tenants/{id}` and `DELETE /admin/tenants/{id}` only. `403` on every other route. |
| Tenant | `POST /admin/tenants` or `POST /admin/tenants/{id}/keys` | The sandboxes of its tenant only. No admin route. |

A small installation can use an admin key alone, without tenants.

A missing or unknown key gets `401`. A sandbox of another tenant gets the same `404` as an id that does not exist.

A provisioner key is for automation that creates and deletes tenants. It can set `max_sandboxes` only from `1` to `SANDBOX_API_DEFAULT_MAX_SANDBOXES`. It cannot make keys for an existing tenant, so it cannot reach the sandboxes of tenants. It can delete only a tenant that owns no sandbox. It can create any number of tenants.

The service shows a tenant key one time, when it makes the key. It stores only the SHA-256 hash of the key and an 8-character prefix.

The service remembers each tenant key lookup, also of an unknown key, for `SANDBOX_API_KEY_CACHE_TTL` (default `15s`, `0` = no cache). A revoke of a key and a delete of a tenant clear their entries at once. The cache holds at most 10,000 entries.

### Request tracing

Each request gets a trace id. The log events of the request have it as `trace_id` ([observability.md](observability.md)). A client can send a [W3C `traceparent`](https://www.w3.org/TR/trace-context/#traceparent-header) header to give its own trace id:

```
traceparent: 00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01
```

The header is optional. The service replaces a missing or malformed value with a new one. Responses do not return the trace id.

### Sandbox activity

The idle sweeper stops and deletes sandboxes by their `last_active_at` ([idle windows](limits.md#sandbox-lifetime)).

- An exec, file or task response from the sandbox counts as activity, from its start to its end. An open response, such as an execution stream, counts for at most `SANDBOX_API_MAX_RESPONSE_ACTIVITY` (default `30m`).
- A `4xx` response from the sandbox counts. `GET /sandboxes/{id}`, a `5xx` response and a `404` for a sandbox that the runner does not know do not count. So a client that retries on a broken sandbox does not keep it.
- The service writes `last_active_at` every `SANDBOX_API_ACTIVITY_WRITE_INTERVAL` (default `5s`), in the background. The value can be up to two intervals behind the last request. The sweeper waits that much longer before a stop, and twice that much longer before a delete.
- A request that wakes a stopped sandbox, or that comes after a quiet time, asks for a write at once. The write also sets `status` to `running`.

---

## Error Response Format

```json
{
  "error": "string",
  "code": 400
}
```

### HTTP 503 (transient) vs 502 (not retryable)

- **503 Service Unavailable**: retry the same request after a delay. Examples: the service holds its maximum number of sandboxes (`no_capacity`), the daemon of the sandbox does not answer, or the sandbox did not start.
- **502 Bad Gateway**: the same request will fail again. Examples: the service could not delete a sandbox, or code sandboxes are disabled.

### HTTP 429 — too many requests in progress

Two limits cap the requests that are in progress at the same time. Neither is a rate.

- **Per tenant**: all keys of a tenant together. Requests with an admin key are not counted.
- **Per sandbox**: exec, file and task requests of one sandbox, from all keys.

Their sizes are `SANDBOX_API_MAX_INFLIGHT_PER_TENANT` and `SANDBOX_RUNNER_MAX_INFLIGHT_PER_SANDBOX` in [configuration.md](configuration.md#tenants-and-requests). The service refuses a request over a limit before the request reaches the sandbox:

```
HTTP/1.1 429 Too Many Requests
Retry-After: 1

{"error":"too many requests in progress for this tenant","code":429,"reason":"tenant_request_limit"}
```

`reason` is `tenant_request_limit` or `sandbox_request_limit`. The per-sandbox body has no `code`. A stream counts until it ends, and a create counts until the sandbox is made. Execution and task `DELETE`s have limits of their own, 16 per tenant and 4 per sandbox, so a client can cancel work while the other limits are full. A retry after the delay is safe.

### HTTP 409 `sandbox_restarted` — the sandbox came back without its memory

When the daemon of a sandbox ends by itself, the next request starts the sandbox again. The files stay. All that was in memory is lost. That request waits for the start and then fails with `409`, so the client learns of the loss:

```
HTTP/1.1 409 Conflict
X-Sandbox-Restarted: 1

{"error":"sandbox restarted after guest crash; state in memory was lost","reason":"sandbox_restarted"}
```

Retry one time. The sandbox runs when this answer arrives, so there is no `Retry-After`. Do not retry without a record of the loss.

Match on the header `X-Sandbox-Restarted: 1`, which `Access-Control-Expose-Headers` lists for browser clients, or on `reason` in the body. The body has no `code`. All requests that wait for the same start get the `409`. Later requests get their usual answers. `status` in `GET /sandboxes/{id}` stays `running`.

What the client loses:

- Running processes. A server that an earlier execution started is gone. Start it again.
- Executions. `GET /sandboxes/{id}/executions/{exec_id}` returns `404 execution not found`, also for a command that completed before the crash. `DELETE` of an execution returns `204`.
- The effect of a caller-supplied `exec_id`. A `POST` with an id that ran before the restart runs the command again.

An idle stop and a restart of the service lose the same three things, because they end all processes of the sandbox. The next request starts the sandbox again and gets no `409` and no header. After an idle stop, `status` is `stopped` until that request. A restart of the service does not change `status`. An ephemeral sandbox is never `stopped`: the sweeper deletes it (see `ephemeral` under `POST /sandboxes`).

### HTTP 404 `sandbox not found`

The id is unknown, the sandbox belongs to another tenant, or the sandbox is past its idle delete window (`SANDBOX_API_IDLE_DELETE_AFTER`, default `24h`; `SANDBOX_API_IDLE_STOP_AFTER` for an ephemeral sandbox). When the database has a sandbox that the runner does not know, an exec or file request gets `404` and the service removes the record. A `404` from the daemon, for example `execution not found` or a missing file, does not remove the sandbox.

---

## Endpoints

### GET /healthz

Health check. No authentication required.

**Response:** `200 OK`

```json
{"status": "ok"}
```

**Example:**

```bash
curl http://localhost:8080/healthz
```

---

### GET /metrics

Prometheus metrics of the service. Served only when `SANDBOX_API_METRICS_ENABLED=true`. The route needs no API key, so firewall its port.

`SANDBOX_API_METRICS_LISTEN_ADDR` can name another port. A listener of its own then serves the route, and this path is `404` on the API port. See [configuration.md](configuration.md#metrics). The series are in [observability.md](observability.md#metrics).

**Response:** `200 OK` with `Content-Type: text/plain; version=0.0.4`.

**Example:**

```bash
curl http://localhost:8080/metrics
# with SANDBOX_API_METRICS_LISTEN_ADDR=127.0.0.1:9100
curl http://127.0.0.1:9100/metrics
```

---

### GET /sandboxes

List sandboxes, ordered by creation time (newest first).

- Admin key: all sandboxes, or one owner's with `?tenant_id=`
- Tenant key: only sandboxes owned by that tenant

Sandboxes past their idle-delete window stay listed until the sweeper removes them, even though `GET /sandboxes/{id}` already returns `404` for them.

**Query parameters:**

- `tenant_id` (admin only) — a tenant UUID, or `__admin__` for sandboxes created with an admin key. An unknown tenant yields `[]`.

**Response:** `200 OK`

```json
[
  {
    "id": "uuid",
    "status": "string",
    "created_at": 1700000000,
    "last_active_at": 1700000000,
    "ephemeral": false,
    "egress": "public",
    "tenant_id": "uuid"
  }
]
```

`tenant_id` is the owning tenant, or `__admin__` for an admin-owned sandbox. A tenant key only ever sees its own id.

**Errors:** `400` `tenant_id` is neither a UUID nor `__admin__`, or is given more than once, `403` `tenant_id` sent with a tenant key

**Examples:**

```bash
curl http://localhost:8080/sandboxes \
  -H "X-Api-Key: YOUR_API_KEY"

# One tenant's sandboxes (admin key)
curl "http://localhost:8080/sandboxes?tenant_id=0f0e0d0c-0000-4000-8000-000000000001" \
  -H "X-Api-Key: ADMIN_KEY"
```

---

### POST /sandboxes

Create a sandbox. With no request body, the service generates a UUID. Callers may instead supply a lowercase UUID to create or reconnect to a deterministic sandbox:

```json
{
  "id": "550e8400-e29b-41d4-a716-446655440000"
}
```

If that ID still belongs to the caller and is within its idle-delete window, the existing sandbox is returned, or `409` if the request names an `egress` that differs from that of the sandbox. If it has passed the window, the stale sandbox is deleted before the ID is reused. If the ID belongs to another tenant (or to admin when the caller is a tenant), the request fails with `409`.

A client that disconnects before the response does not cancel the create. If the create succeeds, the sandbox exists. The client finds it in the list, or with the same request and the same `id`.

When the service holds `SANDBOX_RUNNER_CAPACITY_TOTAL` sandboxes, it refuses the create and creates nothing:

```
HTTP/1.1 503 Service Unavailable
Retry-After: 1

{"error":"sandbox runners are at capacity","code":503,"reason":"no_capacity"}
```

The request is safe to repeat, also without an `id`. Match on `reason`.

**Request body fields** (all optional, body at most 16 KiB):

- `id` — lowercase UUID to create or reconnect to, as above.
- `ephemeral` (boolean, default `false`) — delete the sandbox, not stop it, when it has been idle for `SANDBOX_API_IDLE_STOP_AFTER` (default `1h`; `SANDBOX_API_IDLE_DELETE_AFTER` when idle stop is disabled; never when the two are `0`). It never has `status: "stopped"`. After the window, `GET`, exec and file requests return `404` and the sweeper removes it. Fixed at creation: a reconnect to an existing `id` keeps the value of the sandbox.

```json
{
  "ephemeral": true
}
```

- `egress` (string, default `"public"`) — outbound network policy. `"public"`: the internet, minus the [denied ranges](sandlock.md#network). `"none"`: no network, DNS included. Fixed at creation: a reconnect to an existing `id` with a different mode gets `409`.
- `volumes` (array) — accepted for clients of the upstream service. The service has no volumes. A volume with `"optional": true` is left out: the `201` answer lists it in `volumes` with `"attached": false` and `"reason": "not_found"`. A volume that is not optional gets `400`. Files for all sandboxes go into `/shared` ([sandlock.md](sandlock.md#files)).

Unknown fields return `400`.

With a tenant key, the tenant owns the sandbox and the sandbox counts toward the `max_sandboxes` quota of the tenant (`403` when the quota is full). With an admin key, the owner is `__admin__`, no quota applies, and tenant keys cannot see the sandbox.

The quota holds for concurrent creates. Before a create, the service counts the saved sandboxes of the tenant and its creates in progress. It checks the quota again when it saves the sandbox, which catches a quota that was lowered during the create. The service then deletes the sandbox it made and answers `403`.

The limits of a sandbox (memory, CPU, processes) are in [sandlock.md](sandlock.md#limits).

**Response:** `201 Created` for a new sandbox, or `200 OK` for an existing sandbox with the supplied id

```json
{
  "id": "uuid",
  "status": "string",
  "created_at": 1700000000,
  "last_active_at": 1700000000,
  "ephemeral": false,
  "egress": "public",
  "tenant_id": "uuid"
}
```

**Errors:** `400` invalid request body, id or `egress`, or a volume that is not optional, `403` tenant sandbox quota exceeded, `409` the id belongs to another tenant, to an admin or to a code sandbox, the sandbox exists with a different `egress`, or the tenant was deleted during the create, `429` [too many requests in progress](#http-429--too-many-requests-in-progress), `500` the sandbox did not start, `502` the delete of a sandbox past its idle window failed, `503` `no_capacity` (see above)

**Examples:**

```bash
# Server-generated ID
curl -X POST http://localhost:8080/sandboxes \
  -H "X-Api-Key: YOUR_API_KEY"

# Caller-supplied deterministic ID
curl -X POST http://localhost:8080/sandboxes \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"id":"550e8400-e29b-41d4-a716-446655440000"}'

# Ephemeral
curl -X POST http://localhost:8080/sandboxes \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"ephemeral":true}'

# No egress
curl -X POST http://localhost:8080/sandboxes \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"egress":"none"}'
```

---

### GET /sandboxes/{id}

Get sandbox details.

This request does not count as [sandbox activity](#sandbox-activity).

**Path Parameters:**
- `id` — Sandbox UUID

**Response:** `200 OK`

```json
{
  "id": "uuid",
  "status": "string",
  "created_at": 1700000000,
  "last_active_at": 1700000000,
  "ephemeral": false,
  "egress": "public",
  "tenant_id": "uuid"
}
```

`status` is `running` or `stopped`; an ephemeral sandbox is only ever `running`. `egress` is the mode the sandbox was created with. `tenant_id` is the owner, `__admin__` for an admin-owned sandbox.

**Errors:** `400` invalid id, `404` not found

**Example:**

```bash
curl http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000 \
  -H "X-Api-Key: YOUR_API_KEY"
```

---

### DELETE /sandboxes/{id}

Delete a sandbox.

**Path Parameters:**
- `id` — Sandbox UUID

**Response:** `204 No Content`

**Errors:** `400` invalid id, `404` sandbox not found (unknown id, or not owned by the caller), `502` the service could not delete the sandbox (the sandbox stays, retry)

**Example:**

```bash
curl -X DELETE http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000 \
  -H "X-Api-Key: YOUR_API_KEY"
```

---

### POST /sandboxes/{id}/executions

Execute a command in a sandbox. The command runs in a **daemon-side execution** whose
lifetime is independent of the HTTP stream — disconnecting only stops the event stream,
it does not kill the process; cancel with `DELETE /sandboxes/{id}/executions/{exec_id}`
(the SDK does this when `abortSignal` fires). Response is streamed as newline-delimited JSON.

**Path Parameters:**
- `id` — Sandbox UUID

**Request Body:**

```json
{
  "command": "echo hello",
  "env": {"KEY": "value"},
  "workdir": "/home",
  "timeout_ms": 300000,
  "exec_id": "client-generated-uuid"
}
```

| Field              | Type              | Required | Default        |
|--------------------|-------------------|----------|----------------|
| `command`          | string            | yes      |                |
| `env`              | map[string]string | no       | `{}`           |
| `workdir`          | string            | no       | `""`           |
| `timeout_ms`       | int64             | no       | `300000` (5m)  |
| `exec_id`          | string            | no       | generated UUID |

`timeout_ms` can be at most `SANDBOX_RUNNER_MAX_EXEC_TIMEOUT` ([configuration.md](configuration.md#tenants-and-requests)). A larger value gets `400` with the maximum.

The command is always executed via `/bin/sh -c` so that shell features (tilde expansion,
pipes, redirects, etc.) work consistently.

`env` accepts an object of key-value pairs: `{"KEY": "VALUE"}`.

**Sandbox environment.** A command starts with `HOME` set to the home of the sandbox and this `PATH`:

```
$HOME/venv/bin:$HOME/.npm-global/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
```

`env` layers on top, so a supplied `PATH` replaces this one.

**Home directory.** Requests can name the home as `/home/user`: the service maps that prefix to the real home in file paths, in `workdir`, in `env` values and in the text of a command. In the output of a command the service maps the real home back to `/home/user`. A path that a program builds itself is not mapped, so use `$HOME` or `~` there. A path outside the home and the system directories gives a permission error. Details: [sandlock.md](sandlock.md#the-home-directory).

A sandbox has no root and no `sudo`, so `apt-get` does not work. Install packages
unprivileged instead. Each command below writes only under the home:

| To install | Run |
| --- | --- |
| A PyPI package | `pip install <name>` — `python3` and `pip` come from the virtual environment at `$HOME/venv` |
| A global npm package | `npm install -g <name>` — writes to `$HOME/.npm-global`, whose `bin` is on `PATH` |
| A project npm package | `npm install <name>` in the project directory |

The image carries a C and C++ compiler, `make` and the Python headers, so a
source build works too. It carries no other library's development headers, and a
sandbox cannot add them.

`exec_id`, when provided, sets the execution identifier. If an execution with that ID
already exists, the response follows it instead of starting a new command. This lets the
client define the ID upfront and resume even if the initial connection drops before any
events are received. If omitted, the server generates a UUID.

**Response:** `200 OK` — `Content-Type: application/x-ndjson`

**Response Headers:**
- `X-Exec-Id` — The execution identifier (either the client-supplied `exec_id` or the server-generated UUID). Useful for resuming via the GET endpoint if the stream disconnects before the `started` event arrives.

Stream of JSON objects, one per line. The first event is always a `started` event:

```jsonl
{"seq": 0, "type": "started", "exec_id": "a1b2c3d4-..."}
{"seq": 1, "type": "stdout", "data": "hello\n"}
{"seq": 2, "type": "stderr", "data": "warning: ..."}
{"seq": 3, "type": "exit", "exit_code": 0, "success": true, "execution_time_ms": 42, "timed_out": false, "killed": false}
```

All events include a monotonically increasing `seq` number. The `started` event provides
the `exec_id` needed for the resume and cancel endpoints.

Each `stdout` and `stderr` event usually holds one line. An output line longer than 64 KiB
is sent as several events, and only the last one ends with `\n`. `stdout` and `stderr`
events can interleave, so append the `data` of each event to a separate buffer for its
`type`.

The `exit` event includes:
- `success` — `true` when `exit_code == 0`
- `execution_time_ms` — wall-clock execution time in milliseconds
- `timed_out` — `true` if the process was killed due to timeout
- `killed` — `true` if the process was terminated by a signal

When the stream from the daemon breaks, the service resumes it (up to 3 retries, the
first after 50 ms). If the retries fail, the response body ends. The status line was
already `200 OK`, so **a stream that ends without an `exit` or `error` event has not
completed**. Treat it as a failure, not as an empty result. The same applies when the
connection between the client and the service drops.

Recovery is the client's job: the execution outlives the stream, so reconnect with
`GET /sandboxes/{id}/executions/{exec_id}?after=<last seq>&follow=true`. The SDK does this
automatically (up to 10 attempts, 250 ms apart) and throws `SandboxServiceError` if the
execution still has not produced an `exit` event.

Events are kept in a bounded buffer (16 MiB per execution; completed executions are
retained for 10 minutes — see `SANDBOX_EXEC_*` in [configuration.md](configuration.md#tenants-and-requests)).
When the buffer is exhausted, old events are discarded and stale resume requests return `410 Gone`.

**Errors:** `400` invalid id, missing command or `timeout_ms` above the maximum, `404` sandbox not found, `409` [`sandbox_restarted`](#http-409-sandbox_restarted--the-sandbox-came-back-without-its-memory), `410` the execution exists but its history is no longer retained, `429` [too many requests in progress](#http-429--too-many-requests-in-progress), `502` and `503` as in [HTTP 503 (transient) vs 502 (not retryable)](#http-503-transient-vs-502-not-retryable). The file routes and `GET` of an execution can return these three too.

**Example:**

```bash
curl -X POST http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/executions \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"command": "echo hello", "timeout_ms": 10000}'
```

---

### GET /sandboxes/{id}/executions/{exec_id}

Resume or replay an execution stream. Use this to reconnect after a transient
stream disconnect without re-executing the command.

**Path Parameters:**
- `id` — Sandbox UUID
- `exec_id` — Execution ID (from the `started` event)

**Query Parameters:**
- `after` — Sequence number; only events with `seq > after` are returned (default: all events)
- `follow` — `true` to keep the stream open until the command finishes (default: `false`)

When `follow=false`, the endpoint returns retained events as a one-shot snapshot.
When `follow=true`, it streams events until an `exit` or `error` event is sent,
or the client disconnects.

**Response:** `200 OK` — `Content-Type: application/x-ndjson`

Same NDJSON event format as `POST /sandboxes/{id}/executions`.

**Errors:** `400` invalid parameters, `404` execution not found, `410` requested history is no longer retained, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
# Resume from sequence 5
curl "http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/executions/a1b2c3d4-...?after=5&follow=true" \
  -H "X-Api-Key: YOUR_API_KEY"
```

---

### DELETE /sandboxes/{id}/executions/{exec_id}

Delete an execution. Kills the running process (if still active) and immediately
removes the execution state from memory. After deletion, the execution can no
longer be resumed or queried. The operation is idempotent — deleting a
nonexistent execution returns `204`.

This route does not start a stopped sandbox. An execution is only in the memory of
the daemon, so a sandbox that is stopped, or whose daemon ended, has lost it. The
service then answers `204` and starts nothing. The route never returns
`409 sandbox_restarted`, so the next request that a client reads gets that report.
The SDK deletes an execution in the background after each command.

**Path Parameters:**
- `id` — Sandbox UUID
- `exec_id` — Execution ID (from the `started` event)

**Response:** `204 No Content`

**Errors:** `400` invalid id, `404` sandbox not found, `429` past this route's own limits (see [HTTP 429](#http-429--too-many-requests-in-progress)), `503` if the sandbox does not answer within 10 seconds

**Example:**

```bash
curl -X DELETE http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/executions/a1b2c3d4-... \
  -H "X-Api-Key: YOUR_API_KEY"
```

---

### GET /sandboxes/{id}/files

List files in a sandbox directory.

**Path Parameters:**
- `id` — Sandbox UUID

**Query Parameters:**
- `path` — Directory path (default: `/home/user`; a sandbox cannot read `/`)
- `recursive` — `true` to list recursively (default: `false`)
- `extension` — Filter by file extension, e.g. `.ts` (default: none)

**Response:** `200 OK`

```json
[
  {
    "name": "file.txt",
    "size": 1024,
    "is_dir": false,
    "type": "file",
    "mod_time": "2024-01-01T00:00:00Z"
  }
]
```

**Errors:** `400` invalid id, or `path` is not a directory when `recursive` is not `true`, `403` the sandbox has no access to the path, `404` directory not found, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
curl "http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/files?path=/home&recursive=true&extension=.ts" \
  -H "X-Api-Key: YOUR_API_KEY"
```

---

### GET /sandboxes/{id}/files/content

Download a file from a sandbox.

**Path Parameters:**
- `id` — Sandbox UUID

**Query Parameters:**
- `path` — File path (required)

**Response:** `200 OK` — `Content-Type: application/octet-stream`

Raw file contents.

**Errors:** `400` invalid id, missing path or path is a directory, `403` the sandbox has no access to the path, `404` file not found, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
curl "http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/files/content?path=/home/user/file.txt" \
  -H "X-Api-Key: YOUR_API_KEY" \
  -o file.txt
```

---

### PUT /sandboxes/{id}/files

Upload (write) a file to a sandbox.

**Path Parameters:**
- `id` — Sandbox UUID

**Query Parameters:**
- `path` — Destination file path (required)
- `overwrite` — `false` to prevent overwriting existing files (default: `true`)

**Request:**
- `Content-Type: application/octet-stream`
- Body: raw file contents
- Max size: 10 MiB (`SANDBOX_API_MAX_FILE_BYTES`)

**Response:** `200 OK`

**Errors:** `400` invalid id, missing path or path is a directory, `403` the sandbox has no access to the path, `409` file exists (when `overwrite=false`), `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
curl -X PUT "http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/files?path=/home/user/file.txt" \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/octet-stream" \
  --data-binary @local-file.txt
```

---

### POST /sandboxes/{id}/files/archive

Write many files in one request from a tar archive, plain or gzip-compressed. Parent directories are created and existing files are overwritten, as with `PUT /sandboxes/{id}/files`.

**Path Parameters:**
- `id` — Sandbox UUID

**Query Parameters:**
- `path` — Directory to unpack into (required); created if missing

**Request:**
- `Content-Type: application/x-tar` or `application/gzip`; gzip is recognised from the body, not the header
- Body: a tar archive whose entry paths are relative to `path`. For a `path` above `/home/user`, such as `/`, the entries must name the home (`home/user/...`): a sandbox can write its home only, and an entry outside it gets `403`
- Max size: 10 MiB, compressed (`SANDBOX_API_MAX_FILE_BYTES`)

Only regular files and directories are accepted. An entry with an absolute path or a `..` component, a link, device, FIFO or sparse file, or a path that resolves outside `path` (for example through a symlink already in the sandbox) is refused with `400` naming the entry. Modes, owners and times in the archive are ignored: new files get `0644` and new directories `0755`, while existing ones keep theirs, as with `PUT /sandboxes/{id}/files`.

Entries are written in order. The first one that fails stops the request, and the entries before it stay written. Nothing limits the unpacked size of an archive: a sandbox has no disk quota.

**Response:** `200 OK` with the number of regular files written and their total size.

```json
{"files": 150, "bytes": 123456}
```

**Errors:** `400` invalid id, missing path, path is not a directory, unreadable archive or refused entry, `403` the sandbox has no access to the path, `404` sandbox not found, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
tar -czf - -C ./kb . | curl -X POST "http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/files/archive?path=/home/user/kb" \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/gzip" \
  --data-binary @-
```

---

### POST /sandboxes/{id}/files

Append data to a file in a sandbox. Creates the file if it doesn't exist.

**Path Parameters:**
- `id` — Sandbox UUID

**Query Parameters:**
- `path` — File path (required)

**Request:**
- `Content-Type: application/octet-stream`
- Body: raw data to append
- Max size: 10 MiB (`SANDBOX_API_MAX_FILE_BYTES`)

**Response:** `200 OK`

**Errors:** `400` invalid id, missing path or path is a directory, `403` the sandbox has no access to the path, `404` path not found, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
curl -X POST "http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/files?path=/home/user/log.txt" \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/octet-stream" \
  --data-binary "new log line\n"
```

---

### DELETE /sandboxes/{id}/files

Delete a file or directory from a sandbox.

**Path Parameters:**
- `id` — Sandbox UUID

**Query Parameters:**
- `path` — File or directory path (required)
- `recursive` — `true` to remove non-empty directories (default: `false`)
- `force` — `true` to ignore "not found" errors (default: `false`)

**Response:** `204 No Content`

**Errors:** `400` invalid id, missing path or a parent in `path` is not a directory, `403` the sandbox has no access to the path, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
curl -X DELETE "http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/files?path=/home/user/dir&recursive=true&force=true" \
  -H "X-Api-Key: YOUR_API_KEY"
```

---

### POST /sandboxes/{id}/files/copy

Copy a file or directory within a sandbox.

**Path Parameters:**
- `id` — Sandbox UUID

**Request Body:**

```json
{
  "src": "/home/user/file.txt",
  "dest": "/home/user/file-copy.txt",
  "recursive": false,
  "overwrite": false
}
```

| Field       | Type   | Required | Default |
|-------------|--------|----------|---------|
| `src`       | string | yes      |         |
| `dest`      | string | yes      |         |
| `recursive` | bool   | no       | `false` |
| `overwrite` | bool   | no       | `false` |

**Response:** `200 OK`

**Errors:** `400` invalid id, missing src/dest, `dest` has a file as a parent or `src` and `dest` are a directory and a file, `403` the sandbox has no access to the path, `404` source not found, `409` destination exists, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
curl -X POST http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/files/copy \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"src": "/home/file.txt", "dest": "/tmp/file.txt", "overwrite": true}'
```

---

### POST /sandboxes/{id}/files/move

Move (rename) a file or directory within a sandbox.

**Path Parameters:**
- `id` — Sandbox UUID

**Request Body:**

```json
{
  "src": "/home/user/old.txt",
  "dest": "/home/user/new.txt",
  "overwrite": false
}
```

| Field       | Type   | Required | Default |
|-------------|--------|----------|---------|
| `src`       | string | yes      |         |
| `dest`      | string | yes      |         |
| `overwrite` | bool   | no       | `false` |

**Response:** `200 OK`

**Errors:** `400` invalid id, missing src/dest, `dest` has a file as a parent or `src` and `dest` are a directory and a file, `403` the sandbox has no access to the path, `404` source not found, `409` destination exists, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
curl -X POST http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/files/move \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"src": "/home/old.txt", "dest": "/home/new.txt"}'
```

---

### POST /sandboxes/{id}/mkdir

Create a directory in a sandbox.

**Path Parameters:**
- `id` — Sandbox UUID

**Query Parameters:**
- `path` — Directory path (required)
- `recursive` — `true` to create parent directories as needed (default: `false`)

**Response:** `201 Created`

**Errors:** `400` invalid id, missing path or a parent in `path` is not a directory, `403` the sandbox has no access to the path, `409` directory already exists, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
curl -X POST "http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/mkdir?path=/home/user/newdir&recursive=true" \
  -H "X-Api-Key: YOUR_API_KEY"
```

---

### GET /sandboxes/{id}/stat

Get file or directory metadata.

**Path Parameters:**
- `id` — Sandbox UUID

**Query Parameters:**
- `path` — File or directory path (required)

**Response:** `200 OK`

```json
{
  "name": "file.txt",
  "path": "/home/user/file.txt",
  "type": "file",
  "size": 1024,
  "created_at": "2024-01-01T00:00:00Z",
  "modified_at": "2024-01-01T00:00:00Z"
}
```

`exists()` can be derived: a `200` means the file exists, a `404` means it doesn't.

**Errors:** `400` invalid id, missing path or a parent in `path` is not a directory, `403` the sandbox has no access to the path, `404` file not found, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
curl "http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/stat?path=/home/user/file.txt" \
  -H "X-Api-Key: YOUR_API_KEY"
```

---

## Code sandboxes

Sandboxes for the code execution. Admin and tenant keys; provisioner keys get `403`, and a missing or unknown key gets `401`. With an admin key the sandbox is owned by `__admin__`, a single tenant for all admin keys.

The `/sandboxes` routes do not serve code sandboxes: they answer `404` for a code sandbox's id, leave code sandboxes out of `GET /sandboxes`, and `POST /sandboxes` answers `409` for an id a code sandbox has.

### POST /code/sandboxes

Return the current code sandbox of a name, or create one. The client picks the name and the service picks the `id`.

```json
{
  "name": "550e8400-e29b-41d4-a716-446655440000",
  "runtime": "n8n-js",
  "runtimeVersion": "2.42.0",
  "maxConcurrency": 2,
  "memoryMb": 512,
  "idleTimeoutMs": 30000,
  "maxAgeMs": 60000
}
```

**Request body fields:**

- `name` (required) — 1 to 128 characters from `A-Z`, `a-z`, `0-9`, `.`, `_`, `:` and `-`, not only dots. A name points to at most one current sandbox per tenant. Other tenants can use the same name.
- `runtime` (required) — `n8n-js` or `n8n-python`. The image has no `n8n-python` runtime, so that value gets `502` ([sandlock.md](sandlock.md#code-sandboxes)).
- `runtimeVersion` (required) — up to 64 characters from `A-Z`, `a-z`, `0-9`, `.`, `+` and `-`.
- `maxConcurrency` (required) — number of lanes, greater than `0` and at most `SANDBOX_API_CODE_MAX_CONCURRENCY` (`32`). A lane runs one task at a time.
- `memoryMb` (required) — at least `64`. The memory limit of the sandbox, to which the service adds a fixed amount for the runtime itself ([sandlock.md](sandlock.md#code-sandboxes)). The service refuses more than its maximum (`SANDBOX_RUNNER_CODE_MAX_MEMORY_MB`) with `400`.
- `idleTimeoutMs` (optional) — `0` or more and at most `SANDBOX_API_CODE_MAX_IDLE_TIMEOUT`; `0` or left out means not set.
- `maxAgeMs` (optional) — `0` or more; `0` or left out means not set.

The service refuses a value over a maximum with `400`. It does not lower the value. A maximum applies when a sandbox is created: a create that returns the current sandbox of the name does not check it.

Unknown fields return `400`. The service applies `runtime`, `maxConcurrency` and `memoryMb`, and stores the other settings but does not apply them. The CPU limit comes from the configuration. Every code sandbox has egress `none` and is ephemeral (see `POST /sandboxes`).

The create starts no process. The first task starts the code daemon and the runtime, so an image fault that stops them shows as a failed task, not as a failed create.

The service has these routes and creates code sandboxes only when `SANDBOX_API_CODE_SANDBOXES_ENABLED` and `SANDBOX_RUNNER_CODE_SANDBOXES_ENABLED` are `true`. The image sets the two.

A create for a name that already has a current sandbox returns that sandbox with `200` if the settings are equal. If any setting differs, it returns `409` with reason `sandbox_settings_mismatch`. Concurrent creates of one name get the same sandbox. A sandbox past its idle window is deleted, and the name gets a new sandbox.

With a tenant key, the sandbox counts toward the tenant's `max_sandboxes` quota. The `503` `no_capacity` answer works as for `POST /sandboxes`.

**Response:** `201 Created` for a new sandbox, `200 OK` for the current sandbox of the name

```json
{
  "id": "uuid",
  "name": "550e8400-e29b-41d4-a716-446655440000",
  "created": true,
  "state": "ready",
  "limits": { "maxConcurrency": 4, "memoryMb": 512, "idleTimeoutMs": 3600000 }
}
```

- `limits` — the limits the sandbox runs with. `maxConcurrency` and `memoryMb` are the values of the request. `idleTimeoutMs` is the idle window of the service ([limits](limits.md)), `0` for none: the service does not apply the `idleTimeoutMs` of the request.

**Errors:** `400` invalid request body, or a limit over its maximum, `401` missing or unknown API key, `403` provisioner key, or tenant sandbox quota exceeded, `409` `sandbox_settings_mismatch` or tenant deleted, `429` [too many requests in progress](#http-429--too-many-requests-in-progress), `502` code sandboxes are disabled or the image has no such runtime, or deleting a sandbox past its idle window failed, `503` `no_capacity`, the runner is not ready for code sandboxes (retry), or the name moved to another sandbox during the create (retry)

**Example:**

```bash
curl -X POST http://localhost:8080/code/sandboxes \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"name":"scope-1","runtime":"n8n-js","runtimeVersion":"2.42.0","maxConcurrency":2,"memoryMb":512}'
```

### POST /code/sandboxes/{id}/tasks

Runs a task in a code sandbox. The service sends the request body to the code daemon in the sandbox. It sends the events of the daemon back as an `application/x-ndjson` stream. The daemon defines the format of the body and of the events.

The spec must set `timeoutMs`, the execution timeout of the task in milliseconds. A missing, zero or negative value gets `400`. A value above [`CODE_DAEMON_MAX_TASK_TIMEOUT`](configuration.md#code-daemon) (default 1 min) is lowered to it. A task that runs too long ends with an `error` event with code `timeout`.

Closing the stream before the terminal event cancels the task, like [`DELETE`](#delete-codesandboxesidtaskstaskid). A cancelled task ends with an `error` event with code `cancelled`. A task that finishes before it stops sends its result instead. At a timeout or a cancel, the daemon asks the shared runtime of the sandbox to stop the task. If the runtime confirms it, the other tasks and later tasks run as before. If the runtime does not stop the task in 5 s, the daemon stops the runtime at once, and its other tasks end with code `crashed`. The daemon does not restart the runtime, so all later tasks in the sandbox fail. To run more tasks, delete the sandbox and create a new one.

By default, the input files can be at most 64 MiB in total ([limits](limits.md)). The body must arrive in 30 s ([time limits](limits.md#time-limits-on-requests)). An open request counts toward the [in-progress limits](#http-429--too-many-requests-in-progress) and keeps the sandbox active.

**Errors:** `400` invalid id or body too large, `401` missing or unknown API key, `403` provisioner key, `404` no code sandbox with this id for the caller, or the sandbox was idle too long, `429` [too many requests in progress](#http-429--too-many-requests-in-progress), `503` runner or daemon not available. The daemon sends all other statuses. Over HTTP/1, an error can arrive before the upload ends. The service then closes the connection.

**Example:**

```bash
curl -N -X POST http://localhost:8080/code/sandboxes/SANDBOX_ID/tasks \
  -H "X-Api-Key: YOUR_API_KEY" \
  -F 'spec={"taskId":"t_1","timeoutMs":30000};type=application/json' \
  -F 'input=@task.json;filename=task.json'
```

### DELETE /code/sandboxes/{id}/tasks/{taskId}

Cancels a running task in a code sandbox, or removes the output files of a finished task. A cancelled task's stream ends with an `error` event with code `cancelled`. If the runtime does not confirm the cancel in 5 s, the daemon stops it (see [above](#post-codesandboxesidtasks)).

This route does not wake a stopped sandbox. A stopped sandbox has no running task, so the runner answers `404`. Task `DELETE`s share the [limits of execution `DELETE`s](#http-429--too-many-requests-in-progress).

**Path Parameters:**
- `id` — Code sandbox UUID
- `taskId` — The `taskId` of the task spec

**Response:** `202 Accepted` when the cancel is requested. The response does not wait for the task to stop. `204 No Content` when the task has finished: the daemon removes the task's output files at once. If the daemon is sending the terminal event, the response waits until it is sent. A task that has finished but has not sent its terminal event yet also gets `202`. The daemon then discards its output files, and that event is `done` with no outputs, never `output_limit`. The same applies to a task that finishes while it is being cancelled. Without a `DELETE`, the daemon removes output files after [`CODE_DAEMON_OUTPUT_TTL`](configuration.md#code-daemon).

**Errors:** `400` invalid id, `401` missing or unknown API key, `403` provisioner key, `404` no code sandbox with this id for the caller, or no running task with this id (body `{"code":"not_found","message":"task not running"}`), `429` too many `DELETE`s in progress, `503` runner or daemon not available.

**Example:**

```bash
curl -X DELETE http://localhost:8080/code/sandboxes/SANDBOX_ID/tasks/t_1 \
  -H "X-Api-Key: YOUR_API_KEY"
```

### GET /code/sandboxes/{id}/tasks/{taskId}/outputs/{path}

Gets an output file of a task in a code sandbox. The `done` event of a task lists its output files in `outputs` and gives the time until which the daemon keeps them in `outputExpiresAt`. The daemon keeps the files of 256 tasks and removes the oldest first ([limits](limits.md#code-sandbox-tasks)). The service sends the request to the code daemon in the sandbox and sends the answer of the daemon back, with no buffering. The daemon answers `200` with the file as `application/octet-stream`, or `404` when the task has no such output file, for example after a [`DELETE`](#delete-codesandboxesidtaskstaskid) or once [`CODE_DAEMON_OUTPUT_TTL`](configuration.md#code-daemon) has passed.

**Path Parameters:**
- `id` — Code sandbox UUID
- `taskId` — The `taskId` of the task spec: 1 to 128 characters from `A-Z`, `a-z`, `0-9`, `_` and `-`
- `path` — The `path` of a file in the `outputs` of the task's `done` event. It can contain `/`. At most 1024 bytes, with no `\`. A path with an empty, `.` or `..` element gets a `307` redirect to the cleaned path, or `400` when the element is percent-encoded

A request counts toward the [in-progress limits](#http-429--too-many-requests-in-progress) and keeps the sandbox active.

**Errors:** `400` invalid id, task id or path, `401` missing or unknown API key, `403` provisioner key, `404` no code sandbox with this id for the caller, or the sandbox was idle too long, `409` `sandbox_restarted`, `429` [too many requests in progress](#http-429--too-many-requests-in-progress), `502` the daemon answered with a redirect, `503` daemon not available. The daemon sends all other statuses, but never a `3xx`.

**Example:**

```bash
curl -X GET http://localhost:8080/code/sandboxes/SANDBOX_ID/tasks/t_1/outputs/result.json \
  -H "X-Api-Key: YOUR_API_KEY" -o result.json
```

### DELETE /code/sandboxes/{id}

Delete a code sandbox. This stops all its tasks. When the response of an open task request has started, its event stream stops without a `done` or `error` event. When it has not started, the request gets an error status, for example `503` or `404`.

**Response:** `204 No Content`

**Errors:** `400` invalid id, `401` missing or unknown API key, `403` provisioner key, `404` no code sandbox with this id for the caller, `502` the runner did not delete the sandbox (the sandbox stays, retry)

**Example:**

```bash
curl -X DELETE http://localhost:8080/code/sandboxes/SANDBOX_ID \
  -H "X-Api-Key: YOUR_API_KEY"
```

### DELETE /code/sandboxes/names/{name}

Delete all code sandboxes of a name in the caller's tenant: the current sandbox and the draining sandboxes that no longer hold the name. This stops all their tasks. With an admin key, the tenant is `__admin__`. A sandbox that a create makes while the delete runs can stay.

**Response:** `204 No Content`

**Errors:** `400` invalid name, `401` missing or unknown API key, `403` provisioner key, `404` no code sandbox with this name for the caller, `502` the runner did not delete one or more sandboxes (the service tries all of them; the ones not deleted stay, retry)

**Example:**

```bash
curl -X DELETE http://localhost:8080/code/sandboxes/names/scope-1 \
  -H "X-Api-Key: YOUR_API_KEY"
```

---

## Admin: tenants and API keys

All `/admin/*` routes require an admin API key (`SANDBOX_API_KEYS`) unless marked "Admin or provisioner". Any other key receives `403`.

### GET /admin/tenants

Admin only. List tenants.

**Response:** `200 OK`

```json
[
  {
    "id": "uuid",
    "name": "string",
    "external_ref": "string",
    "max_sandboxes": 50,
    "created_at": 1700000000
  }
]
```

### POST /admin/tenants

Admin or provisioner. Create a tenant. By default also mints one API key (`create_key` defaults to `true`).

**Request body (optional):**

```json
{
  "name": "my-instance",
  "external_ref": "n8n-instance-id",
  "max_sandboxes": 50,
  "create_key": true
}
```

| Field          | Type   | Required | Default |
|----------------|--------|----------|---------|
| `name`         | string | no       | `""` |
| `external_ref` | string | no       | `""` |
| `max_sandboxes`| int    | no       | `SANDBOX_API_DEFAULT_MAX_SANDBOXES` (`50`) |
| `create_key`   | bool   | no       | `true` |

`name` is an optional human-readable label. `external_ref` is an optional opaque id from the caller (for example an n8n instance id); the API does not enforce uniqueness. Unknown fields return `400`.

`max_sandboxes` is the per-tenant sandbox quota (`0` = unlimited). Must be between `0` and `2147483647`. When omitted, the service default applies. With a provisioner key an explicit value must be between `1` and `SANDBOX_API_DEFAULT_MAX_SANDBOXES`; `0` and larger values return `400`.

**Response:** `201 Created`

```json
{
  "tenant": {
    "id": "uuid",
    "name": "my-instance",
    "external_ref": "n8n-instance-id",
    "max_sandboxes": 50,
    "created_at": 1700000000
  },
  "key": {
    "id": "uuid",
    "tenant_id": "uuid",
    "prefix": "a1b2c3d4",
    "created_at": 1700000000,
    "api_key": "sbk_a1b2c3d4_…"
  }
}
```

The plaintext `api_key` is only returned on create. Store it securely.

**Example:**

```bash
curl -X POST http://localhost:8080/admin/tenants \
  -H "X-Api-Key: ADMIN_KEY" \
  -H "Content-Type: application/json" \
  -d '{"name":"cloud-instance-1","external_ref":"inst_123"}'
```

### GET /admin/tenants/{id}

Admin only. Get a tenant by id.

### PATCH /admin/tenants/{id}

Admin or provisioner. Change a tenant's limits. A provisioner key may change any tenant, not only the ones it created.

**Request body:**

```json
{
  "max_sandboxes": 20
}
```

`max_sandboxes` is required and has the same bounds as on [create](#post-admintenants): `0`…`2147483647` with an admin key, `1`…`SANDBOX_API_DEFAULT_MAX_SANDBOXES` with a provisioner key. Unknown fields return `400`.

The tenant's sandboxes are never touched. If the new limit is below the tenant's current count, creating a new sandbox returns `403` until the tenant is below it again.

**Response:** `200 OK` with the updated tenant, as `GET /admin/tenants/{id}` returns it.

```json
{
  "id": "uuid",
  "name": "my-instance",
  "external_ref": "n8n-instance-id",
  "max_sandboxes": 20,
  "created_at": 1700000000
}
```

**Errors:** `400` invalid tenant id, invalid body, or `max_sandboxes` missing or out of bounds, `403` tenant key, `404` tenant not found

**Example:**

```bash
curl -X PATCH http://localhost:8080/admin/tenants/0f0e0d0c-0000-4000-8000-000000000001 \
  -H "X-Api-Key: PROVISIONER_KEY" \
  -H "Content-Type: application/json" \
  -d '{"max_sandboxes":20}'
```

### DELETE /admin/tenants/{id}

Admin or provisioner. Delete a tenant and its API keys (`204`).

Fails with `409 Conflict` if the tenant still owns sandboxes — delete those first with an admin key or the tenant's own key; a provisioner key cannot. This avoids orphaning running sandboxes after credentials are removed.

The check and the delete are one database transaction, and the save of a new sandbox is another. So a create that is in progress during the delete cannot leave a sandbox without a tenant: that create gets `409`.

### GET /admin/tenants/{id}/keys

Admin only. List API key metadata for a tenant (no plaintext secrets).

### POST /admin/tenants/{id}/keys

Admin only. Mint an additional API key for the tenant. Returns plaintext `api_key` once (`201`).

### DELETE /admin/tenants/{id}/keys/{keyId}

Admin only. Revoke an API key (`204`). The service refuses the key from the next request on. Execution streams that are already open continue.
