# Sandlock runtime

How the service keeps sandboxes, and what the confinement does and does not cover.

## One process

```text
client ─ REST (X-Api-Key) ─▶ sandbox-service
                               API handlers ─▶ SQLite (api.db)
                                    │ in process
                               runner ─▶ sandlock runtime
                                    │ sandlock            │ HTTP over a Unix socket
                               ┌────▼─────────────────────▼────┐
                               │ sandbox: sandbox-daemon and   │
                               │ the commands it starts        │
                               └───────────────────────────────┘
```

- `cmd/sandbox-service` holds the API and the runner. The API reaches the runner through an in-process listener (`internal/inprocess`), not through a port.
- A sandbox is one [sandlock](https://github.com/multikernel/sandlock) sandbox that runs `sandbox-daemon`. Each command the daemon starts inherits the confinement. A [code sandbox](#code-sandboxes) runs `code-daemon` in the same way.
- The runner reaches a daemon through the Unix socket `run/daemon.sock` in the directory of the sandbox. The sandbox can write that directory, so the runner uses a connection only if the process that listens is the daemon it started, and the daemon serves a connection only after it got its token (`SANDBOX_DAEMON_TOKEN` or `CODE_DAEMON_TOKEN`, new for each start).
- Source: `internal/sandlock` (policy and start), `internal/runner/runtime/sandlock` (lifecycle), `internal/daemon` (the sandbox daemon), `internal/codedaemon` (the code daemon), `internal/daemonlisten` (socket and token), `code-runtime/` (the runtimes of code sandboxes).

Sandlock makes no mount, PID, network or user namespace. Landlock confines the file system, signals and abstract Unix sockets in the kernel. A seccomp supervisor in the service process confines the network, filters `/proc` and enforces the limits.

## Requirements

- Linux, x86_64, kernel 6.12 or newer (Landlock ABI 6). ABI 6 scopes signals, which sandboxes need because they all have the same user.
- The binary built with the `sandlock` tag, and `libsandlock_ffi.so` of the same version as the Go module (see `Dockerfile`).

- In Docker: `seccomp=unconfined` for the container of the service. sandlock cannot start a sandbox under the default seccomp profile of Docker. The container needs no capability and no root; each sandbox gets the seccomp filter of sandlock.

At startup the service starts one probe sandbox. If the probe fails, the service exits. There is no mode without confinement.

## Lifecycle

| Operation | What happens |
| --- | --- |
| Create | Makes `<data>/sandboxes/<id>/{home,run,tmp}`, copies the home template, starts the daemon and waits until it runs a command. |
| Stop (idle) | Kills every process of the sandbox. The files stay. |
| Wake | The next request starts the daemon again. |
| Crash | A daemon that ends by itself is reported one time: the next request gets `409 sandbox_restarted`, as with the upstream runners. |
| Delete | Kills the processes and removes the directory. |
| Background jobs | A process that a command leaves behind runs until the sandbox stops. The daemon becomes its parent when its own parent ends. |
| Service restart | No sandbox process outlives the service. Every sandbox on disk is stopped, and the next request starts it. A sandbox directory that the database does not know is removed. |

A stopped sandbox keeps its capacity slot (`SANDBOX_RUNNER_CAPACITY_TOTAL`).

## Files

A sandbox can read:

- `/usr`, `/bin`, `/sbin`, `/lib`, `/lib64`;
- the parts of `/etc` that programs need (certificates, `resolv.conf`, `hosts`, `passwd`, `group`, time zone, linker and Python configuration);
- `/proc`, filtered by sandlock;
- `/shared` (`SANDBOX_SANDLOCK_SHARED_DIR`), a directory for files that all sandboxes share. `compose.yaml` mounts the host directory `./shared` there, read-only;
- the paths in `SANDBOX_SANDLOCK_READABLE_PATHS`.

A sandbox can write:

- its own `home`, `run` and `tmp` directories;
- `/dev/null`, `/dev/zero`, `/dev/urandom`, `/dev/random`.

Every other path gives a permission error. This includes `/tmp`, the database, and the directories of other sandboxes. `TMPDIR` points to the `tmp` directory of the sandbox.

### The home directory

The API documents `/home/user` as the home of a sandbox. The real home is `<data>/sandboxes/<id>/home`, because a sandbox has no file system view of its own. The daemon maps `/home/user` to the real home:

| Where | Mapped |
| --- | --- |
| Paths of the file API (`path`, `src`, `dest`) | Yes |
| `workdir` of an execution | Yes |
| Values in `env` of an execution | Yes |
| The text of a command | Yes, unless `SANDBOX_SANDLOCK_REWRITE_COMMAND_HOME=false` |
| The output of a command (`stdout`, `stderr`) | Yes, the other way: the real home becomes `/home/user`, so `pwd` and `echo $HOME` print `/home/user`. Off with `SANDBOX_SANDLOCK_REWRITE_OUTPUT_HOME=false` |
| A file that a command writes | No: it holds the real path. `cat` of that file prints `/home/user`, so do not write the output back as the file |
| A path that a program builds itself | No: use `$HOME` or `~` |

In command text, `/home/user` is mapped where it is a full path prefix. `/home/username` and `/mnt/home/user` stay as they are. In the output, a path at the 64 KiB limit of one output event can be left as it is or mapped by mistake.

`HOME` and `PATH` of a command use the real home. The virtual environment is at `$HOME/venv` and the npm prefix is `$HOME/.npm-global`.

The mapping is for compatibility. It is not a security boundary: Landlock keeps a sandbox in its directories whatever path a request names.

### The home template

The image holds the template at `/opt/sandbox/template`: a Python virtual environment, and `workspace` with the packages of `sandbox-workspace/`. Build with `N8N_WORKFLOW_SDK_VERSION`, `N8N_TSX_VERSION` and `N8N_TYPESCRIPT_VERSION` to pin `@n8n/workflow-sdk`, `tsx` and `typescript` to the versions that the n8n instance asks for ([connect-n8n.md](connect-n8n.md#package-versions-in-the-image)), so that npm in a sandbox downloads less. The `npm install` of n8n is in [connect-n8n.md](connect-n8n.md#the-npm-install-of-n8n). On create the runtime copies it with `cp -a --reflink=auto`, replaces the template path in the scripts of the virtual environment, and writes `.npmrc`.

## Code sandboxes

A code sandbox ([API](API.md#code-sandboxes)) runs the tasks of the n8n Code node. It is one sandlock sandbox that runs `code-daemon`, and the daemon starts one runtime process for all tasks of the sandbox.

| Topic | Behaviour |
| --- | --- |
| Create | Makes `<data>/sandboxes/<id>/{work,run,tmp}` and starts no process. The first task starts the daemon and the runtime (less than 1 s). |
| Files | Reads the system paths and the runtime in `/opt/sandbox/code-runtime`. Writes `work`, `run` and `tmp`. No home, no `/shared`, no `SANDBOX_SANDLOCK_READABLE_PATHS`. |
| Network | None. |
| Memory | `memoryMb` of the create plus `SANDBOX_SANDLOCK_CODE_MEMORY_OVERHEAD_MB`. The daemon and Node reserve about 700 MB before a task runs, and sandlock counts reserved memory. |
| CPU, processes | `SANDBOX_RUNNER_CODE_CPU_PERCENT`, `SANDBOX_RUNNER_DEFAULT_PIDS_MAX`. |
| Stop, wake, delete, restart | As for other sandboxes. A stop ends the runtime, so the next task starts a new one. |

Runtimes:

| `runtime` | State |
| --- | --- |
| `n8n-js` | `code-runtime/n8n-js/runtime.cjs`. It reads and writes version 1 of the n8n task format (`@n8n/code-task-contract`) and makes the built-ins (`$input`, `$json`, `$('Node')`) with the `n8n-workflow` package of the version in `code-runtime/n8n-js/package.json`. `runtimeVersion` of the create is stored and not used. |
| `n8n-python` | Not in the image. A create gets `502`. The n8n task format has no Python tasks. |

`code-runtime/runtimes.json` lists the runtimes. Root owns `/opt/sandbox/code-runtime` in the image, so no sandbox and not the service can change the code that all code sandboxes run.

A task that changes `$execution.customData` or the workflow static data does not return the change: the result has no `customData` and no `staticData`.

The runtime cannot stop a task. At a timeout or a cancel the daemon stops the runtime after 5 s. Later tasks of that sandbox then fail, and the client must delete the sandbox. A task that takes more memory than the limit ends the runtime in the same way.

The vm context of a task is not a boundary. Task code can get the Node process and then has what the sandbox has: its three directories, no network, and the token of its own daemon. The token gives it no more, because the daemon runs in the same confinement.

The tasks of one code sandbox are not isolated from each other. A task can read the files of the other tasks, end them, and send tasks to its own daemon. The limits of the daemon are for well-behaved code. Give each trust domain its own code sandbox.

## Network

All sandboxes share the network of the container.

| Egress | Rules |
| --- | --- |
| `none` | No network: no TCP, no UDP, no DNS. |
| `public` | Everything is allowed, then the denied ranges are removed. A deny rule wins over an allow rule. |

Denied by default for `public`:

- private and special ranges: `0.0.0.0/8`, `10.0.0.0/8`, `100.64.0.0/10`, `169.254.0.0/16` (cloud metadata), `172.16.0.0/12`, `192.168.0.0/16`, `198.18.0.0/15`, `224.0.0.0/4`, `240.0.0.0/4`, `168.63.129.16`, `fc00::/7`, `fe80::/10`, `ff00::/8`;
- loopback: `127.0.0.0/8`, `::1`, and the unspecified addresses. This keeps a sandbox away from the API port of the service.

The name servers in `/etc/resolv.conf` stay reachable on port 53 only, also when they are in a denied range (the Docker resolver is `127.0.0.11`).

The ports of the service itself (`SANDBOX_API_LISTEN_ADDR`, `SANDBOX_API_METRICS_LISTEN_ADDR`) are always denied on every address of the container, also when the two deny switches are off.

A sandbox cannot listen on a TCP port unless `SANDBOX_SANDLOCK_NET_ALLOW_BIND` allows it.

Behind a proxy on a private address, add the address of the proxy to `SANDBOX_SANDLOCK_NET_DENY_EXEMPT`. A command gets no proxy variables from the service: the client sends them in `env`.

## Limits

| Limit | Variable | Default | Notes |
| --- | --- | --- | --- |
| Memory | `SANDBOX_RUNNER_DEFAULT_MEMORY_MB` | 2048 | For the whole sandbox. Counts the anonymous memory that processes reserve, not what they use. Node does not start with 512, and `npx tsx` needs about 3072. |
| Processes | `SANDBOX_RUNNER_DEFAULT_PIDS_MAX` | 256 | Processes at one time. Threads do not count. |
| CPU | `SANDBOX_RUNNER_DEFAULT_CPU_PERCENT` | 100 | Up to 100: a throttle, as a percentage of one core. Above 100: the sandbox is pinned to that many cores, which all sandboxes share. |
| Sandboxes | `SANDBOX_RUNNER_CAPACITY_TOTAL` | 1000 | Running and stopped. |

There is no disk quota. The size of the data volume is the only limit, and one sandbox can fill it.

The limits of the container (`mem_limit`, `pids_limit` in `compose.yaml`) cap all sandboxes together. With the defaults, 16 sandboxes at their process limit use the 4096 processes of the container, and 4 sandboxes at their memory limit use its 8 GB. Set `SANDBOX_PIDS_LIMIT` and `SANDBOX_MEMORY_LIMIT` in `.env` for the load that you expect.

## Configuration

The variables of the upstream API (`SANDBOX_API_*`) keep their meaning, except the ones for runners, gRPC, TLS, Postgres, volumes and the scaler, which the service does not read. `SANDBOX_API_KEYS` is the only required variable.

| Variable | Default | Meaning |
| --- | --- | --- |
| `SANDBOX_API_DATA_DIR` | `/var/lib/sandbox` in the image | Database and sandbox directories. |
| `SANDBOX_RUNNER_DATA_DIR` | the API data dir | Set it to keep the sandbox directories in another place. |
| `SANDBOX_SANDLOCK_TEMPLATE_DIR` | `/opt/sandbox/template` | The home template. |
| `SANDBOX_SANDLOCK_DAEMON_PATH` | `/usr/local/bin/sandbox-daemon` | The daemon binary. Sandboxes must be able to read it. |
| `SANDBOX_SANDLOCK_SHARED_DIR` | `/shared` | A directory every sandbox can read, at the same path. Empty for none. A directory that does not exist is left out. |
| `SANDBOX_SANDLOCK_READABLE_PATHS` | empty | More read-only paths for every sandbox, comma-separated. |
| `SANDBOX_SANDLOCK_REWRITE_COMMAND_HOME` | `true` | Map `/home/user` in command text. |
| `SANDBOX_SANDLOCK_REWRITE_OUTPUT_HOME` | `true` | Map the real home in the output of commands to `/home/user`. n8n reads the home of a sandbox from the output of `echo $HOME`. |
| `SANDBOX_API_CODE_SANDBOXES_ENABLED`, `SANDBOX_RUNNER_CODE_SANDBOXES_ENABLED` | `true` in the image | Serve the code sandbox routes and create code sandboxes. Set the two to the same value. |
| `SANDBOX_RUNNER_CODE_MAX_MEMORY_MB` | `1024` | The largest `memoryMb` a create can ask for. |
| `SANDBOX_API_CODE_MAX_CONCURRENCY`, `SANDBOX_API_CODE_MAX_IDLE_TIMEOUT` | `32`, `1h` | The largest `maxConcurrency` and `idleTimeoutMs` a create can ask for. |
| `SANDBOX_RUNNER_CODE_CPU_PERCENT` | `100` | CPU limit of a code sandbox, as `SANDBOX_RUNNER_DEFAULT_CPU_PERCENT`. |
| `SANDBOX_SANDLOCK_CODE_MEMORY_OVERHEAD_MB` | `1024` | Added to `memoryMb` of a code sandbox. |
| `SANDBOX_SANDLOCK_CODE_DAEMON_PATH` | `/usr/local/bin/code-daemon` | The code daemon binary. Code sandboxes must be able to read it. |
| `SANDBOX_SANDLOCK_CODE_RUNTIME_DIR` | `/opt/sandbox/code-runtime` | The runtime registry and the runtimes. |
| `CODE_DAEMON_MAX_TASK_TIMEOUT`, `CODE_DAEMON_MAX_INPUT_BYTES`, `CODE_DAEMON_MAX_OUTPUT_BYTES`, `CODE_DAEMON_MAX_FILES`, `CODE_DAEMON_OUTPUT_TTL`, `CODE_DAEMON_MAX_RETAINED_OUTPUT_BYTES`, `CODE_DAEMON_RUNTIME_LOG_WRITES`, `CODE_DAEMON_LOG_LEVEL` | see [configuration](configuration.md#code-daemon) | Set them on the service. It gives them to each code daemon. |
| `SANDBOX_SANDLOCK_NET_DENY_PRIVATE` | `true` | Deny the private and special ranges. |
| `SANDBOX_SANDLOCK_NET_DENY_LOOPBACK` | `true` | Deny loopback. |
| `SANDBOX_SANDLOCK_NET_DENY_EXEMPT` | empty | IP addresses and CIDR ranges that stay reachable in the denied ranges, comma-separated. |
| `SANDBOX_SANDLOCK_NET_DENY` | empty | More deny rules, separated by semicolons: `IP`, `CIDR` or `*`, with optional `:ports` and an optional `tcp://` or `udp://` scheme. A rule with no scheme is for TCP. No host names. |
| `SANDBOX_SANDLOCK_NET_ALLOW_BIND` | empty | TCP ports a sandbox can listen on: ports, ranges (`3000-3010`) or `*`. |

The data dir must be short enough for a Unix socket path: `<data>/sandboxes/<id>/run/daemon.sock` can have 107 bytes. It can contain only letters, digits and the characters `/ . _ -`. No readable path can contain it or be in it.

### Settings file

The settings of the sandboxes can also go into a YAML file. The service reads `/etc/sandbox/sandlock.yaml` when that file exists. `SANDBOX_SANDLOCK_CONFIG_FILE` names another file, which must exist. With `compose.yaml`, copy `config/sandlock.example.yaml` to `config/sandlock.yaml`: the directory `config` is mounted at `/etc/sandbox`, and `SANDBOX_CONFIG_DIR` in `.env` names another directory.

Each key stands for a variable and has its rules. A variable that the environment sets wins over the file. An empty variable counts as unset, so it does not clear a value of the file. A key with no value and an empty list count as unset. The file holds one YAML document. An unknown key, or a value that does not parse, stops the service at startup. The service reads the file at startup only.

| Key | Variable |
| --- | --- |
| `limits.memory_mb` | `SANDBOX_RUNNER_DEFAULT_MEMORY_MB` |
| `limits.cpu_percent` | `SANDBOX_RUNNER_DEFAULT_CPU_PERCENT` |
| `limits.pids_max` | `SANDBOX_RUNNER_DEFAULT_PIDS_MAX` |
| `limits.capacity_total` | `SANDBOX_RUNNER_CAPACITY_TOTAL` |
| `files.template_dir` | `SANDBOX_SANDLOCK_TEMPLATE_DIR` |
| `files.daemon_path` | `SANDBOX_SANDLOCK_DAEMON_PATH` |
| `files.shared_dir` | `SANDBOX_SANDLOCK_SHARED_DIR` |
| `files.readable_paths` (list) | `SANDBOX_SANDLOCK_READABLE_PATHS` |
| `files.rewrite_command_home` | `SANDBOX_SANDLOCK_REWRITE_COMMAND_HOME` |
| `files.rewrite_output_home` | `SANDBOX_SANDLOCK_REWRITE_OUTPUT_HOME` |
| `network.deny_private` | `SANDBOX_SANDLOCK_NET_DENY_PRIVATE` |
| `network.deny_loopback` | `SANDBOX_SANDLOCK_NET_DENY_LOOPBACK` |
| `network.deny_exempt` (list) | `SANDBOX_SANDLOCK_NET_DENY_EXEMPT` |
| `network.deny` (list) | `SANDBOX_SANDLOCK_NET_DENY` |
| `network.allow_bind` (list) | `SANDBOX_SANDLOCK_NET_ALLOW_BIND` |
| `daemon.exec_max_event_bytes` | `SANDBOX_EXEC_MAX_EVENT_BYTES` |
| `daemon.exec_retain` | `SANDBOX_EXEC_RETAIN` |
| `daemon.log_level` | `SANDBOX_DAEMON_LOG_LEVEL` |
| `code.max_memory_mb` | `SANDBOX_RUNNER_CODE_MAX_MEMORY_MB` |
| `code.max_concurrency` | `SANDBOX_API_CODE_MAX_CONCURRENCY` |
| `code.max_idle_timeout` | `SANDBOX_API_CODE_MAX_IDLE_TIMEOUT` |
| `code.cpu_percent` | `SANDBOX_RUNNER_CODE_CPU_PERCENT` |
| `code.memory_overhead_mb` | `SANDBOX_SANDLOCK_CODE_MEMORY_OVERHEAD_MB` |
| `code.daemon_path` | `SANDBOX_SANDLOCK_CODE_DAEMON_PATH` |
| `code.runtime_dir` | `SANDBOX_SANDLOCK_CODE_RUNTIME_DIR` |
| `code.daemon.max_task_timeout` | `CODE_DAEMON_MAX_TASK_TIMEOUT` |
| `code.daemon.max_input_bytes` | `CODE_DAEMON_MAX_INPUT_BYTES` |
| `code.daemon.max_output_bytes` | `CODE_DAEMON_MAX_OUTPUT_BYTES` |
| `code.daemon.max_files` | `CODE_DAEMON_MAX_FILES` |
| `code.daemon.output_ttl` | `CODE_DAEMON_OUTPUT_TTL` |
| `code.daemon.max_retained_output_bytes` | `CODE_DAEMON_MAX_RETAINED_OUTPUT_BYTES` |
| `code.daemon.runtime_log_writes` | `CODE_DAEMON_RUNTIME_LOG_WRITES` |
| `code.daemon.log_level` | `CODE_DAEMON_LOG_LEVEL` |

The file does not turn code sandboxes on or off: the image does that with `SANDBOX_API_CODE_SANDBOXES_ENABLED` and `SANDBOX_RUNNER_CODE_SANDBOXES_ENABLED`. The path of the file is absolute. The service does not start when a readable path of the sandboxes contains the directory of the file.

## Not supported

| Feature | Behaviour |
| --- | --- |
| Volumes on create, shared volumes | Removed. A create with an optional volume reports it as not attached; a volume that is not optional gets `400`. Use `/shared`. |
| Code sandboxes with the `n8n-python` runtime | `502`. See [Code sandboxes](#code-sandboxes). |
| Disk quota | None. |
| Root in the sandbox | None, as upstream. |
| The host name of the container | It does not resolve in a sandbox (`hostname -i` fails). |
| `ps` | Not in the image, as upstream. |

## What the confinement does not cover

- All sandboxes and the service run as the same user, on the same kernel and network. A flaw in the kernel or in sandlock gives a sandbox the container with every other sandbox. A container or a microVM for each sandbox is a stronger boundary.
- The supervisor is a thread of the service. A fault in it stops the service.
- The memory limit is for each sandbox. Only the container limit caps the sum.
- A sandbox can fill the data volume.
- A sandbox can reach every public address unless egress is `none`.
- A sandbox can read the size and the mode of a file whose path it knows, also outside its directories. It cannot list a directory or read a file there.

Use the service for a team that trusts its users and runs code it does not fully trust. Do not use it as the only boundary between hostile tenants.
