# Observability

The service writes JSON log events to its standard output and can serve Prometheus metrics. A trace id joins the log events of one request.

## Logs

`SANDBOX_API_LOG_LEVEL` sets the minimum severity of all events of the service. With `debug`, each output line of a sandbox daemon becomes one `sandbox daemon` event with `sandbox_id` and `line` (at most 4 KiB). `SANDBOX_DAEMON_LOG_LEVEL` and `CODE_DAEMON_LOG_LEVEL` set what the daemons write ([configuration.md](configuration.md)).

With Docker Compose, read the events with `docker compose logs --no-log-prefix sandbox-service`.

## Trace context

The service makes a [W3C trace context](https://www.w3.org/TR/trace-context/) for each request.

- A client can send a `traceparent` header ([API.md](API.md#request-tracing)). The service uses its trace id, parent id and flags only when the value is valid. For all other values it makes a new trace context.
- The service builds the value that it logs from the fields that it read. So a client cannot put text of its choice into the log.
- The service does not read or log `tracestate`.
- `trace_id` is the trace id: 32 hexadecimal characters.
- An event that the service logs with the context of a request has the `trace_id` of that request. The work in the background, such as the idle sweeper, has no trace id.

## Events

### `request` of the API

The API writes one `request` event for each request when the request ends. A request that a middleware refuses also gets one. `GET` and `HEAD` on `/healthz` and `/metrics` get none.

| Field | Notes |
| --- | --- |
| `trace_id`, `method`, `path`, `query`, `status`, `duration_ms` | Always |
| `tenant_id` | Requests with a tenant key |
| `sandbox_id` | Creates, deletes of code sandboxes, and the exec, file and task routes |
| `sandbox_ids` | `DELETE /code/sandboxes/names/{name}`: the sandboxes that were deleted |
| `ttfb_ms` | Exec, file and task routes: the time until the response headers of the runner. For a stream this is not the full response. |
| `runner_redirect_status`, `runner_redirect_location` | Only when the runner answers with a redirect, which the API refuses with `502` |

### `request` of the runner

The runner is in the same process. It writes a second `request` event for each exec, file and task request, with `trace_id`, `method`, `path` and `duration_ms` only. The `path` of a task request starts with `/sandboxes/{id}`. To select the events of the API, select the events that have `status`.

### Sandbox lifecycle

| Event | Level | Fields | When |
| --- | --- | --- | --- |
| `create sandbox succeeded`, `create code sandbox succeeded` | info | `trace_id`, `sandbox_id` | The sandbox is saved in the database |
| `sandbox created` | info | `sandbox_id`, `block_egress`, `code` | The runner made the sandbox |
| `sandbox daemon ended by itself` | warn | `sandbox_id`, `exit_code`, `signal`, `error` | The daemon of a sandbox ended and the service did not stop it |
| `sandbox recovered` | info | `sandbox_id` | A request started such a sandbox again. That request gets `409 sandbox_restarted`. |
| `sandbox stopped` | info | `sandbox_id`, `reason` (`idle`) | The sweeper stopped the sandbox |
| `sandbox deleted` | info | `sandbox_id`; from the sweeper also `reason` (`idle`, `ephemeral`) | The runner removed the sandbox. The sweeper writes a second event. |
| `idle sweep phase done` | info | `phase` (`stop`, `delete`, `ephemeral`), `candidates`, `acted`, `failed`, `elapsed` | One phase of a sweep ended and had candidates |

### Failures

The message of a failed create starts with `create sandbox failed:` or `create code sandbox failed:`. These events have `trace_id`, `sandbox_id` and `error`.

`proxy: daemon request failed` and `exec proxy: daemon request failed` (warn, with `trace_id`, `sandbox_id`, `err`) give the cause of a `503` `daemon temporarily unavailable`.

The other events are diagnostics. Their messages and fields change with the code.

## Metrics

`SANDBOX_API_METRICS_ENABLED=true` serves `/metrics` ([configuration.md](configuration.md#metrics)). The label `role` is `api` for the API and `runner` for the runner of the process.

| Series | Labels | Meaning |
| --- | --- | --- |
| `sandbox_http_requests_total` | `role`, `route`, `method`, `status` | Requests that ended |
| `sandbox_http_request_duration_seconds` | `role`, `route`, `method` | Histogram of the request time |
| `sandbox_http_requests_in_flight` | `role` | Requests in progress |
| `sandbox_http_requests_limited_total` | `role`, `limit` | Requests refused with `429`: `limit="tenant"` with `role="api"`, `limit="sandbox"` with `role="runner"` |
| `sandbox_sandbox_operations_total` | `role="api"`, `operation`, `result` | Create and delete requests for sandboxes and code sandboxes: `operation` is `create` or `delete` |
| `sandbox_sandboxes_active` | `role="api"` | Sandboxes in the database, code sandboxes included |
| `sandbox_container_operations_total` | `role="runner"`, `operation`, `result` | Lifecycle operations of the runner |
| `sandbox_container_operation_duration_seconds` | `role="runner"`, `operation` | Histogram of their time, with buckets from 0.05 s to 120 s |
| `go_*`, `process_*` | | Go runtime and process collectors |

- `route` is the route pattern, for example `/sandboxes/{id}`, not the path. A request that matches no route has `route="unmatched"`. `method` is `other` for a method that is not a standard HTTP method.
- `result` is `success` or `error`.
- `operation` of the runner is `create`, `stop`, `delete`, `ensure_running` (start of a stopped sandbox) or `recover` (start of a sandbox whose daemon ended by itself).
- The names of the runner series say `container` because dashboards of the upstream service use these names.
- When `/metrics` is on the API port, each scrape counts as `route="/metrics"`. With `SANDBOX_API_METRICS_LISTEN_ADDR` on another port it does not.

## Examples

All events of one request:

```sh
docker compose logs --no-log-prefix sandbox-service \
  | jq -R 'fromjson? | select(.trace_id == "4bf92f3577b34da6a3ce929d0e0e4736")'
```

The ten slowest requests of the API:

```sh
docker compose logs --no-log-prefix sandbox-service \
  | jq -R 'fromjson? | select(.msg == "request" and .status != null)' \
  | jq -s 'sort_by(-.duration_ms) | .[:10]'
```
