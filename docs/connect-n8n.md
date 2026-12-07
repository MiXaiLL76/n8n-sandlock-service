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
| Home directory | The real home is not `/home/user`. Requests can use `/home/user`; the output of commands shows the real path. See [sandlock.md](sandlock.md#the-home-directory). |
| Volumes | There are none. A create with an optional volume succeeds and reports the volume with `attached: false`, `reason: not_found`. A create with a volume that is not optional gets `400`. Put shared files into `/shared`. |
| Shared volumes API (`/shared-volumes`) | Removed: `404`. |
| Code sandboxes (`/code/sandboxes`) | On in the image, with the `n8n-js` runtime only. `n8n-python` gets `502`. See [sandlock.md](sandlock.md#code-sandboxes). |
| `/admin/runners`, cordon, `/admin/scaler` | Removed: `404`. |
| Memory | The default limit is 2048 MB of reserved memory for each sandbox. |
| Network | Private addresses and loopback are denied. Behind a proxy on a private address, set `SANDBOX_SANDLOCK_NET_DENY_EXEMPT=<proxy address>` in `.env`. The service gives commands no proxy variables: the client sends them in `env`. |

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
