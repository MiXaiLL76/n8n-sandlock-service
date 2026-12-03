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
- A sandbox is one [sandlock](https://github.com/multikernel/sandlock) sandbox that runs `sandbox-daemon`. Each command the daemon starts inherits the confinement.
- The runner reaches a daemon through the Unix socket `run/daemon.sock` in the directory of the sandbox. The sandbox can write that directory, so the runner uses a connection only if the process that listens is the daemon it started, and the daemon serves a connection only after it got its token (`SANDBOX_DAEMON_TOKEN`, new for each start).
- Source: `internal/sandlock` (policy and start), `internal/runner/runtime/sandlock` (lifecycle), `internal/daemon` (the daemon).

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
| The output of a command | No: `pwd` prints the real path |
| A path that a program builds itself | No: use `$HOME` or `~` |

In command text, `/home/user` is mapped where it is a full path prefix. `/home/username` and `/mnt/home/user` stay as they are.

`HOME` and `PATH` of a command use the real home. The virtual environment is at `$HOME/venv` and the npm prefix is `$HOME/.npm-global`.

The mapping is for compatibility. It is not a security boundary: Landlock keeps a sandbox in its directories whatever path a request names.

### The home template

The image holds the template at `/opt/sandbox/template`: a Python virtual environment, and `workspace` with the packages of `sandbox-workspace/`. On create the runtime copies it with `cp -a --reflink=auto`, replaces the template path in the scripts of the virtual environment, and writes `.npmrc`.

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
| Memory | `SANDBOX_RUNNER_DEFAULT_MEMORY_MB` | 2048 | For the whole sandbox. Counts the anonymous memory that processes reserve, not what they use. Node does not start with 512. |
| Processes | `SANDBOX_RUNNER_DEFAULT_PIDS_MAX` | 256 | Processes at one time. Threads do not count. |
| CPU | `SANDBOX_RUNNER_DEFAULT_CPU_PERCENT` | 100 | Up to 100: a throttle, as a percentage of one core. Above 100: the sandbox is pinned to that many cores, which all sandboxes share. |
| Sandboxes | `SANDBOX_RUNNER_CAPACITY_TOTAL` | 1000 | Running and stopped. |

There is no disk quota. The size of the data volume is the only limit, and one sandbox can fill it.

The limits of the container (`mem_limit`, `pids_limit` in `compose.yaml`) cap all sandboxes together.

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
| `SANDBOX_SANDLOCK_NET_DENY_PRIVATE` | `true` | Deny the private and special ranges. |
| `SANDBOX_SANDLOCK_NET_DENY_LOOPBACK` | `true` | Deny loopback. |
| `SANDBOX_SANDLOCK_NET_DENY_EXEMPT` | empty | IP addresses and CIDR ranges that stay reachable in the denied ranges, comma-separated. |
| `SANDBOX_SANDLOCK_NET_DENY` | empty | More deny rules, separated by semicolons: `IP`, `CIDR` or `*`, with optional `:ports` and an optional `tcp://` or `udp://` scheme. A rule with no scheme is for TCP. No host names. |
| `SANDBOX_SANDLOCK_NET_ALLOW_BIND` | empty | TCP ports a sandbox can listen on: ports, ranges (`3000-3010`) or `*`. |

The data dir must be short enough for a Unix socket path: `<data>/sandboxes/<id>/run/daemon.sock` can have 107 bytes. It can contain only letters, digits and the characters `/ . _ -`. No readable path can contain it or be in it.

## Not supported

| Feature | Behaviour |
| --- | --- |
| Volumes on create, shared volumes | Removed. A create that names `volumes` gets `400`. Use `/shared`. |
| Code sandboxes (`/code/sandboxes`) | Leave `SANDBOX_API_CODE_SANDBOXES_ENABLED` unset. |
| Disk quota | None. |
| Root in the sandbox | None, as upstream. |

## What the confinement does not cover

- All sandboxes and the service run as the same user, on the same kernel and network. A flaw in the kernel or in sandlock gives a sandbox the container with every other sandbox. A container or a microVM for each sandbox is a stronger boundary.
- The supervisor is a thread of the service. A fault in it stops the service.
- The memory limit is for each sandbox. Only the container limit caps the sum.
- A sandbox can fill the data volume.
- A sandbox can reach every public address unless egress is `none`.

Use the service for a team that trusts its users and runs code it does not fully trust. Do not use it as the only boundary between hostile tenants.
