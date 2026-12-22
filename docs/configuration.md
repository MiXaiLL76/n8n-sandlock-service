# Configuration

The service reads environment variables. Surrounding whitespace is ignored, an empty value counts as unset, and a value that does not parse stops the service at startup. `SANDBOX_API_KEYS` is the only required variable.

With `compose.yaml`, put the variables into the file `.env` next to it. The settings of the sandboxes can go into a YAML file in place of variables ([sandlock.md](sandlock.md#settings-file)).

[limits.md](limits.md) lists the limits that clients and operators run into. [sandlock.md](sandlock.md) tells how a sandbox is confined.

## Keys and listeners

| Variable | Default | Description |
| --- | --- | --- |
| `SANDBOX_API_KEYS` | *(required)* | Comma-separated admin API keys. Full access to all sandboxes and to `/admin/tenants`. A small installation can use these alone, without tenant keys. |
| `SANDBOX_API_PROVISIONER_KEYS` | *(empty)* | Comma-separated provisioner API keys: they create, change and delete tenants and nothing else ([API](API.md#api-keys-and-tenants)). When set, startup fails if a key is also in `SANDBOX_API_KEYS` or if `SANDBOX_API_DEFAULT_MAX_SANDBOXES` is `0`. |
| `SANDBOX_API_LISTEN_ADDR` | `:8080` | HTTP listen address. |
| `SANDBOX_API_ENABLE_CORS` | `false` | Send CORS headers that allow all origins. The browser playground needs it. |
| `SANDBOX_API_LOG_LEVEL` | `info` | Minimum log severity (`debug`, `info`, `warn`, `error`). `debug` also logs the output of the daemons. |
| `SANDBOX_API_KEY_CACHE_TTL` | `15s` | How long the service remembers a tenant key lookup (`0`–`1m`, `0` = no cache). A revoke of a key and a delete of a tenant through the API clear it at once. |

## Data

| Variable | Default | Description |
| --- | --- | --- |
| `SANDBOX_API_DATA_DIR` | `/var/lib/n8n-sandbox-api`; the image sets `/var/lib/sandbox` | Directory of the SQLite database `api.db` and of the sandbox directories. It must exist and be writable. Mount a volume there. The rules for its path are in [sandlock.md](sandlock.md#configuration). |
| `SANDBOX_RUNNER_DATA_DIR` | the value of `SANDBOX_API_DATA_DIR` | Set it to keep the sandbox directories in another place. |
| `SANDBOX_API_SQLITE_WAL` | `true` | Open the database in WAL mode with `synchronous=NORMAL`. `false` uses the DELETE rollback journal with `synchronous=FULL`. With `true`, use a local or block volume, not a network file system. |

## Tenants and requests

| Variable | Default | Description |
| --- | --- | --- |
| `SANDBOX_API_DEFAULT_MAX_SANDBOXES` | `50` | Sandbox quota of a tenant when `POST /admin/tenants` leaves `max_sandboxes` out (`0` = no limit), and the highest quota a provisioner key can set. |
| `SANDBOX_API_MAX_INFLIGHT_PER_TENANT` | `512` | Requests a tenant can have in progress at one time, all its keys together. More get `429` ([what counts](API.md#http-429--too-many-requests-in-progress)). `0` = no limit. |
| `SANDBOX_RUNNER_MAX_INFLIGHT_PER_SANDBOX` | `256` | Requests one sandbox can have in progress at one time. More get `429`. `0` = no limit. |
| `SANDBOX_API_MAX_FILE_BYTES`, `SANDBOX_RUNNER_MAX_FILE_BYTES` | `10485760` | Largest file upload (10 MB), also the compressed size of an archive upload. The smaller of the two applies. |
| `SANDBOX_RUNNER_MAX_EXEC_TIMEOUT` | `15m` | Largest `timeout_ms` an execution can ask for. A larger one gets `400`. `0` (no limit) or at least `5m`, the timeout of a command that sets none. Keep `SANDBOX_API_MAX_RESPONSE_ACTIVITY` at least this long. |
| `SANDBOX_EXEC_MAX_EVENT_BYTES` | `16777216` | Bytes of event history a sandbox keeps for each execution (16 MiB). |
| `SANDBOX_EXEC_RETAIN` | `10m` | How long a sandbox keeps a completed execution. |
| `SANDBOX_DAEMON_LOG_LEVEL` | `info` | Minimum log severity of the sandbox daemons. |

The service gives the last three to the daemon of each sandbox.

## Idle sandboxes

| Variable | Default | Description |
| --- | --- | --- |
| `SANDBOX_API_IDLE_STOP_AFTER` | `1h` | Idle time after which the sweeper stops a sandbox, or deletes it if it is `ephemeral`. `0` disables. The stop comes up to twice `SANDBOX_API_ACTIVITY_WRITE_INTERVAL` later, the delete of an ephemeral sandbox up to four times. |
| `SANDBOX_API_IDLE_DELETE_AFTER` | `24h` | Idle time after which the sweeper deletes a sandbox. A request does not wake a sandbox past this window. `0` disables. |
| `SANDBOX_API_IDLE_DELETE_SAFETY_BUFFER` | `1m` | Added to the idle window before a delete, as a guard against a race with a request. |
| `SANDBOX_API_IDLE_SWEEP_INTERVAL` | `1m` | How often the sweeper runs. |
| `SANDBOX_API_IDLE_SWEEP_CONCURRENCY` | `8` | Stops and deletes that one sweep keeps in progress (`1`–`16`). |
| `SANDBOX_API_ACTIVITY_WRITE_INTERVAL` | `5s` | How often the service writes the `last_active_at` of the sandboxes it served (`1s`–`1m`). |
| `SANDBOX_API_MAX_RESPONSE_ACTIVITY` | `30m` | How long an open response, such as an execution stream, keeps its sandbox from going idle (at least `1m`). |

## Sandboxes

The limits of a sandbox, its files and its network are in [sandlock.md](sandlock.md#limits). These variables are described there:

`SANDBOX_RUNNER_DEFAULT_MEMORY_MB`, `SANDBOX_RUNNER_DEFAULT_CPU_PERCENT`, `SANDBOX_RUNNER_DEFAULT_PIDS_MAX`, `SANDBOX_RUNNER_CAPACITY_TOTAL`, `SANDBOX_SANDLOCK_TEMPLATE_DIR`, `SANDBOX_SANDLOCK_DAEMON_PATH`, `SANDBOX_SANDLOCK_SHARED_DIR`, `SANDBOX_SANDLOCK_READABLE_PATHS`, `SANDBOX_SANDLOCK_REWRITE_COMMAND_HOME`, `SANDBOX_SANDLOCK_REWRITE_OUTPUT_HOME`, `SANDBOX_SANDLOCK_NET_DENY_PRIVATE`, `SANDBOX_SANDLOCK_NET_DENY_LOOPBACK`, `SANDBOX_SANDLOCK_NET_DENY_EXEMPT`, `SANDBOX_SANDLOCK_NET_DENY`, `SANDBOX_SANDLOCK_NET_ALLOW_BIND`.

## Code sandboxes

| Variable | Default | Description |
| --- | --- | --- |
| `SANDBOX_API_CODE_SANDBOXES_ENABLED` | `true` in the image | Serve the [code sandbox](API.md#code-sandboxes) routes. When `false`, they answer `404`. |
| `SANDBOX_RUNNER_CODE_SANDBOXES_ENABLED` | `true` in the image | Create code sandboxes. When `false`, a create gets `502`. Set the two to the same value. |
| `SANDBOX_RUNNER_CODE_MAX_MEMORY_MB` | `1024` | Largest `memoryMb` a code sandbox can ask for. A larger one gets `400`. At least `64`. |
| `SANDBOX_API_CODE_MAX_MEMORY_MB` | the value of `SANDBOX_RUNNER_CODE_MAX_MEMORY_MB` | A lower maximum for `memoryMb`. Leave it unset: one maximum is enough. |
| `SANDBOX_API_CODE_MAX_CONCURRENCY` | `32` | Largest `maxConcurrency` a code sandbox can ask for (`1`–`32`). A larger one gets `400`. |
| `SANDBOX_API_CODE_MAX_IDLE_TIMEOUT` | `1h` | Largest `idleTimeoutMs` a code sandbox can ask for, at least `1ms`. A larger one gets `400`. |
| `SANDBOX_RUNNER_CODE_CPU_PERCENT` | `100` | CPU limit of a code sandbox, as a percentage of one core. |
| `SANDBOX_SANDLOCK_CODE_MEMORY_OVERHEAD_MB` | `1024` | Added to `memoryMb` for the code daemon and the runtime ([why](sandlock.md#code-sandboxes)). |
| `SANDBOX_SANDLOCK_CODE_DAEMON_PATH` | `/usr/local/bin/code-daemon` | The code daemon binary. Code sandboxes must be able to read it. |
| `SANDBOX_SANDLOCK_CODE_RUNTIME_DIR` | `/opt/sandbox/code-runtime` | Directory of the runtime registry `runtimes.json` and of the runtimes. Every code sandbox can read it. |
| `SANDBOX_API_MAX_TASK_INPUT_BYTES`, `SANDBOX_RUNNER_MAX_TASK_INPUT_BYTES` | `67108864` | Total size of the input files of a task (64 MiB; up to 1 GiB). The body of a task request can be 1 MiB larger. The smallest of these two and `CODE_DAEMON_MAX_INPUT_BYTES` applies. |

### Code daemon

Set these variables on the service. It gives them to the code daemon of each code sandbox. A value that does not parse stops that daemon, so the tasks of the sandbox fail.

| Variable | Default | Description |
| --- | --- | --- |
| `CODE_DAEMON_MAX_TASK_TIMEOUT` | `1m` | Largest execution timeout of a task (`1ms`–`15m`). A larger `spec.timeoutMs` is lowered to it. Keep `SANDBOX_API_MAX_RESPONSE_ACTIVITY` at least this long. |
| `CODE_DAEMON_MAX_INPUT_BYTES` | `67108864` | Total bytes of the input files of a task, `task.json` included (64 MiB; up to 1 GiB). |
| `CODE_DAEMON_MAX_OUTPUT_BYTES` | `67108864` | Total bytes of the output files a task returns (64 MiB; up to 1 GiB). |
| `CODE_DAEMON_MAX_FILES` | `256` | Most input files, and most output files, of a task (up to `4096`). |
| `CODE_DAEMON_OUTPUT_TTL` | `5m` | How long the daemon keeps the output files of a finished task (`1ms`–`24h`). |
| `CODE_DAEMON_MAX_RETAINED_OUTPUT_BYTES` | `536870912` | Total bytes of kept output files, all tasks of a sandbox together (512 MiB; up to 1 TiB). |
| `CODE_DAEMON_RUNTIME_LOG_WRITES` | `16` | Writes of the runtime to its standard output, and to its standard error, that go into the daemon log, at most 1 KiB each (up to `10000`). Later output is dropped. |
| `CODE_DAEMON_LOG_LEVEL` | `info` | Minimum log severity of the code daemons. |

The service sets the other variables of the code daemon itself: `CODE_DAEMON_LISTEN_ADDR`, `CODE_DAEMON_TOKEN`, `CODE_DAEMON_WORK_DIR`, `CODE_DAEMON_RUNTIMES_FILE`, `CODE_DAEMON_RUNTIME` and `CODE_DAEMON_MAX_CONCURRENCY` (from `maxConcurrency` of the create, at most `32`).

The runtime registry is a JSON object keyed by runtime name. Each entry has a `command`: the executable and its arguments.

```json
{
  "n8n-js": { "command": ["/usr/local/bin/node", "/opt/sandbox/code-runtime/n8n-js/runtime.cjs"] }
}
```

The daemon starts that command one time, when it gets the first task. The runtime must report ready in 15 seconds. A task's input files can make up to 4096 directories, and file paths are at most 1024 bytes. A task fails if its output directory holds a symlink or another entry that is not a regular file or a directory.

## Metrics

| Variable | Default | Description |
| --- | --- | --- |
| `SANDBOX_API_METRICS_ENABLED` | `false` | Serve Prometheus `/metrics`. The route needs no API key, so firewall its port. |
| `SANDBOX_API_METRICS_LISTEN_ADDR` | *(empty)* | `host:port` of a listener for `/metrics` only. Empty, or the port of `SANDBOX_API_LISTEN_ADDR`, keeps `/metrics` on the API listener. |

A listener of its own serves `GET /metrics` and answers `404` for every other path; `/metrics` is then `404` on the API port. No sandbox can connect to either port ([sandlock.md](sandlock.md#network)). The series are in [observability.md](observability.md#metrics).
