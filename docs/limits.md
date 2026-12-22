# Limits

The limits that a client or an operator can reach, with their defaults. The variables are in [configuration.md](configuration.md), the status codes in [API.md](API.md). The limits of one sandbox (memory, CPU, processes, disk, network) are in [sandlock.md](sandlock.md#limits).

## Requests in progress

| Limit | Default | Set by | When reached |
| --- | --- | --- | --- |
| Requests in progress per tenant | 512 | `SANDBOX_API_MAX_INFLIGHT_PER_TENANT` | `429` `tenant_request_limit`, `Retry-After: 1` |
| Execution and task `DELETE`s in progress per tenant | 16 | fixed | the same |
| Requests in progress per sandbox | 256 | `SANDBOX_RUNNER_MAX_INFLIGHT_PER_SANDBOX` | `429` `sandbox_request_limit`, `Retry-After: 1` |
| Execution and task `DELETE`s in progress per sandbox | 4 | fixed | the same |

Creates, exec requests, file requests and code sandbox tasks count. A stream counts until it ends, and a create counts until the sandbox is made. `GET /sandboxes`, `GET` and `DELETE /sandboxes/{id}`, deletes of code sandboxes and admin routes do not count. Requests with an admin key do not count toward the tenant limits. A limit of `0` turns the limit and its `DELETE` limit off. No limit caps all tenants together.

There is no rate limit.

## Sandboxes

| Limit | Default | Set by | When reached |
| --- | --- | --- | --- |
| Sandboxes per tenant, code sandboxes included | 50 | `max_sandboxes` of the tenant. `SANDBOX_API_DEFAULT_MAX_SANDBOXES` gives the default. An admin key can set each value, `0` = no limit. A provisioner key can set 1 to the default. | `403` `tenant sandbox quota exceeded`. A lower quota keeps the sandboxes that exist. |
| Sandboxes in the service, running and stopped | 1000 | `SANDBOX_RUNNER_CAPACITY_TOTAL`, `0` = no limit | `503` `no_capacity`, `Retry-After: 1` |

Sandboxes that an admin key creates count toward no quota.

## Sandbox lifetime

A sandbox has no maximum lifetime. It lives while it is used.

| Limit | Default | Set by |
| --- | --- | --- |
| Idle time before a sandbox is stopped, or deleted if it is `ephemeral` | 1 h | `SANDBOX_API_IDLE_STOP_AFTER` |
| Idle time before a stopped sandbox is deleted. Requests get `404` from then on. | 24 h | `SANDBOX_API_IDLE_DELETE_AFTER` |
| Added wait before a delete | 1 min | `SANDBOX_API_IDLE_DELETE_SAFETY_BUFFER` |
| Time between two runs of the sweeper | 1 min | `SANDBOX_API_IDLE_SWEEP_INTERVAL` |

[API.md](API.md#sandbox-activity) tells what counts as use. A command with no open stream does not count, so an idle stop can end it. Each code sandbox is ephemeral.

## Executions

| Limit | Default | Set by | When reached |
| --- | --- | --- | --- |
| Run time of a command | 5 min | `timeout_ms` | The command is killed. The `exit` event has `timed_out: true`. |
| Largest `timeout_ms` | 15 min | `SANDBOX_RUNNER_MAX_EXEC_TIMEOUT`, `0` = no limit | `400` |
| Commands per sandbox | no limit | | A command continues after its stream ends, so the limit of requests in progress does not cap the commands. |
| Output kept for each execution | 16 MiB | `SANDBOX_EXEC_MAX_EVENT_BYTES` | The oldest events are dropped. A request for them gets `410`. |
| Time a completed execution is kept | 10 min, checked each minute | `SANDBOX_EXEC_RETAIN` | `GET` answers `404`. A `POST` with the same `exec_id` runs the command again. |
| Cancel with `DELETE` | 10 s | fixed | `503` |

One output event holds at most 64 KiB. There is no limit on the total output.

## Code sandbox tasks

| Limit | Default | Set by | When reached |
| --- | --- | --- | --- |
| Run time of a task | required, no default | `spec.timeoutMs` | The task is cancelled. The stream ends with `error` code `timeout`. |
| Largest run time | 1 min, at most 15 min | `CODE_DAEMON_MAX_TASK_TIMEOUT` | A larger `spec.timeoutMs` is lowered to it. |
| Time to stop a task after a timeout, a cancel or a closed stream | 5 s | fixed | The runtime is stopped at once, and its other tasks end with `error` code `crashed`. Later tasks in the sandbox fail. |
| Tasks at one time in a sandbox | `maxConcurrency` of the create, at most 32 | `SANDBOX_API_CODE_MAX_CONCURRENCY` sets the maximum. | `400` on create |
| `idleTimeoutMs` of the create | at most 1 h. The service checks it and does not apply it. | `SANDBOX_API_CODE_MAX_IDLE_TIMEOUT` | `400` on create |
| Output files of a finished task | kept for 5 min; 256 tasks and 512 MiB for all tasks of a sandbox | `CODE_DAEMON_OUTPUT_TTL`, `CODE_DAEMON_MAX_RETAINED_OUTPUT_BYTES`; the number of tasks is fixed | The files are removed, the oldest task first. A download gets `404`. A task whose files are larger than the byte limit ends with `error` code `output_limit`. |
| Cancel with `DELETE` | 10 s | fixed | `503` |

The limits on the files of a task are in [configuration.md](configuration.md#code-daemon).

## Sizes

| Limit | Default | Set by | When reached |
| --- | --- | --- | --- |
| File upload, for each request | 10 MiB | `SANDBOX_API_MAX_FILE_BYTES` and `SANDBOX_RUNNER_MAX_FILE_BYTES`; the lower applies | `400` `request body too large`. Appends can make a file larger. |
| Body of a task request | 64 MiB of input files, plus 1 MiB for the `spec` and the multipart headers | `SANDBOX_API_MAX_TASK_INPUT_BYTES`, `SANDBOX_RUNNER_MAX_TASK_INPUT_BYTES` and `CODE_DAEMON_MAX_INPUT_BYTES`; the lowest applies | `400` `request body too large` |
| Memory of a code sandbox | `memoryMb` of the create, 64 MB to 1024 MB | `SANDBOX_RUNNER_CODE_MAX_MEMORY_MB` sets the maximum. The minimum is fixed. | `400` on create |
| Body of `POST /sandboxes` | 16 KiB | fixed | `400` |
| Body of `POST /code/sandboxes`, and of a tenant create or update | 4 KiB | fixed | `400` |
| Body of an exec, copy or move request | 1 MiB | fixed | `400` |
| File download, file listing, copy, move | no limit | | |
| `GET /sandboxes`, `GET /admin/tenants` | no paging | | |

## Time limits on requests

| What | Limit |
| --- | --- |
| Time to send the request headers | 10 s |
| Time to send the full request, so also an upload | 30 s |
| An idle keep-alive connection | 120 s |
| A response, a stream included | no limit; 30 s on a `/metrics` listener of its own |
| Create of a sandbox | 4 min. The service completes the create also when the client has gone. |
| Start of a stopped sandbox | 2 min; 60 s for its daemon to answer |
| Delete of a sandbox | 2 min |
| Stop or delete of a sandbox by the sweeper | 3 min |
| Shutdown of the service | 30 s for open requests, then 30 s to stop the sandboxes |

The database is one SQLite file with one connection, so a request waits while another request uses the database.

## Retries

`429` and `503` `no_capacity` have `Retry-After: 1`. The other `503`s have none, except a `POST /code/sandboxes` whose name changed during the create.

The [SDK](https://github.com/MiXaiLL76/n8n-sandlock-service/blob/main/sdk/README.md) does not read `Retry-After`. It retries a `429`. It retries a `503` and a network error only for idempotent requests. It retries a create on `503` `no_capacity`. It retries up to 3 times, after 200 ms, then two times longer each time up to 10 s, with jitter. It resumes a broken exec stream up to 10 times for each command, 250 ms apart.
