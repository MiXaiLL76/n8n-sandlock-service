# Connect n8n to the service

What an n8n instance needs to use this service in place of the upstream sandbox service, and how to see what it calls.

## What n8n needs

| Setting | Value |
| --- | --- |
| Base URL | `http://<host>:8080` (plain HTTP; put a TLS proxy in front for other hosts) |
| API key | An admin key from `SANDBOX_API_KEYS`, or a tenant key (below). n8n sends it as `X-Api-Key`. |

The names of the n8n settings for the URL and the key are in the documentation of your n8n version. This repository does not define them.

A tenant key limits n8n to its own sandboxes and to a quota:

```bash
curl -s -X POST http://localhost:8080/admin/tenants \
  -H "X-Api-Key: $SANDBOX_API_KEYS" -H 'Content-Type: application/json' \
  -d '{"name":"n8n","max_sandboxes":50}'
```

The answer has `key.api_key`. It is shown one time.

## Differences from the upstream service

| Topic | Behaviour here |
| --- | --- |
| Home directory | The real home is not `/home/user`. Requests can use `/home/user`, and the output of commands shows `/home/user`: n8n reads the home from `echo $HOME`. See [sandlock.md](sandlock.md#the-home-directory). |
| Volumes | There are none. A create with an optional volume succeeds and reports the volume with `attached: false`, `reason: not_found`. A create with a volume that is not optional gets `400`. Put shared files into `/shared`. |
| Shared volumes API (`/shared-volumes`) | Removed: `404`. |
| Code sandboxes (`/code/sandboxes`) | On in the image, with the `n8n-js` runtime only. `n8n-python` gets `502`. See [sandlock.md](sandlock.md#code-sandboxes). |
| `/admin/runners`, cordon, `/admin/scaler` | Removed: `404`. |
| Memory | The default limit is 2048 MB of reserved memory for each sandbox. |
| Network | Private addresses and loopback are denied. Behind a proxy on a private address, set `SANDBOX_SANDLOCK_NET_DENY_EXEMPT=<proxy address>` in `.env`. The service gives commands no proxy variables: the client sends them in `env`. |

## The npm install of n8n

On the first use of a sandbox, n8n writes its own `package.json` into `workspace` and runs `npm install`. A released n8n (seen with 3.7.4) also uploads its own packages as archives into `workspace/.n8n-packages` and installs them from there. npm gets the dependencies of these packages from the registry, so the sandbox needs a way to the registry. Without one, the install ends after 120 s and n8n starts it again: a command of the n8n assistant then never runs.

### Behind a proxy

npm in a sandbox reads the file `.npm-global/etc/npmrc` of its home, which comes from the home template. Put the proxy into a file `npmrc` next to `compose.yaml`:

```ini
proxy=http://<proxy address>:<port>
https-proxy=http://<proxy address>:<port>
```

Mount it into the template with a file `compose.override.yaml`:

```yaml
services:
  sandbox-service:
    volumes:
      - ./npmrc:/opt/sandbox/template/.npm-global/etc/npmrc:ro
```

A proxy on a private address must also be in `SANDBOX_SANDLOCK_NET_DENY_EXEMPT`. A sandbox that exists keeps the file it has: only a new sandbox gets the change.

### Package versions in the image

The image can hold the versions of `@n8n/workflow-sdk`, `tsx` and `typescript` that n8n asks for, so npm downloads less. Set them in `.env` and build the image again. These are the versions for n8n 3.7.4:

```bash
N8N_WORKFLOW_SDK_VERSION=1.7.2
N8N_TSX_VERSION=4.19.3
N8N_TYPESCRIPT_VERSION=7.0.2
```

A variable that is not set keeps the version of `sandbox-workspace/package.json`. An n8n that uploads no package archives asks for these three packages by version. With the same versions in the image, its `npm install` answers `up to date` and uses no network.

The versions change with n8n: build the image again after an n8n update. Find them in the n8n repository at the tag of your version:

| Package | Where |
| --- | --- |
| `@n8n/workflow-sdk` | `version` in `packages/@n8n/workflow-sdk/package.json` |
| `tsx` | the `tsx@` entry in `pnpm-lock.yaml` |
| `typescript` | `SANDBOX_TYPESCRIPT_VERSION` in `packages/@n8n/instance-ai/src/workspace/sandbox-typescript.ts` |

## What sandbox code must know

- Commands run through `/bin/sh`, which is `dash` in the image, not `bash`.
- `npx tsx` needs more than the default memory limit and is killed (exit code 137). `node file.ts` and `npx tsc --noEmit` work. For `tsx`, set `SANDBOX_RUNNER_DEFAULT_MEMORY_MB=3072` or more.
- A workflow node of n8n runs in n8n and reaches what n8n reaches. Code in a sandbox reaches only what the [network rules](sandlock.md#network) allow.

## See what n8n calls

Each request is one log line with `"msg":"request"` and a `status`. An exec, file or task request has a second `request` line with no `status` ([observability.md](observability.md#events)):

```bash
docker compose logs -f --no-log-prefix sandbox-service | grep '"msg":"request"' | grep '"status":'
```

The fields `method`, `path` and `status` show the route and the result. To list the routes n8n used and how often:

```bash
docker compose logs --no-log-prefix sandbox-service \
  | grep '"msg":"request"' | grep '"status":' \
  | sed -E 's/.*"method":"([A-Z]+)","path":"([^"]*)".*"status":([0-9]+).*/\1 \2 \3/' \
  | sed -E 's/[0-9a-f]{8}-[0-9a-f-]{27}/{id}/g' | sort | uniq -c | sort -rn
```

Look for these lines first:

- `POST /code/sandboxes` with `404`: code sandboxes are off (`SANDBOX_API_CODE_SANDBOXES_ENABLED`). With `502`: n8n asks for a runtime that the image does not have.
- `POST /sandboxes` with `400`: read the body n8n sent. A volume that is not optional gives this status.
- any `5xx`.

Set `SANDBOX_API_LOG_LEVEL=debug` in `.env` for more detail, including the output of the sandbox daemons.

## Check the service before you connect n8n

```bash
python3 scripts/api-check.py http://localhost:8080 "$SANDBOX_API_KEYS"
```

It calls each client route and prints one line for each check.
