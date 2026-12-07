# End-to-end tests

Playwright drives the HTTP API of one service container. `e2e/run.sh` starts the container with Docker Compose (`compose.yaml` plus `e2e/compose.e2e.yaml`), runs the tests and removes the container with its data.

```bash
bash e2e/run.sh
```

It needs a Linux host that can run the service (see [docs/sandlock.md](../docs/sandlock.md)), Docker with Compose, Node, pnpm and make. Arguments go to `playwright test`, for example `bash e2e/run.sh --grep isolation`.

## Phases

| Phase | Playwright project | Specs | Service settings |
| --- | --- | --- | --- |
| 1 | `main` | All specs but the three below | Defaults |
| 2 | `idle` | `sandbox-idle-ttl`, `sandbox-ephemeral`, `sandbox-stop-wake` | Stop after 3s idle, delete after 15s |

The service is made again between the phases. The data volume stays.

## Variables

| Variable | Default | Meaning |
| --- | --- | --- |
| `E2E_COMPOSE_PROJECT` | `sandbox-e2e` | Compose project name. It keeps the run apart from the service of `make up`. |
| `E2E_PORT` | `18080` | Port of the service on the host. |
| `E2E_SKIP_BUILD` | unset | `1`: use the image `n8n-sandlock-service:latest` and the SDK build that are there. |
| `E2E_KEEP` | unset | `1`: leave the service running after the run. |
| `E2E_SANDBOX_PROXY` | unset | Proxy URL for the commands that need the internet. The tests send it in `env`. Set it when sandboxes have no direct way to the internet. |
| `E2E_NET_DENY_EXEMPT` | unset | Value of `SANDBOX_SANDLOCK_NET_DENY_EXEMPT`. Set it to the address of the proxy when the proxy is on a private address. |

The `.env` file of the repository is not used.

## Specs

- `isolation.spec.ts` and `network-isolation.spec.ts` are tables 6 and 7 of [feat_sandlock_testing.md](../feat_sandlock_testing.md). The number of the row is in the name of the test.
- `service-restart.spec.ts` restarts and kills the service.
- Tests that look into the container (`docker compose exec`, `docker inspect`) are skipped when `e2e/run.sh` did not start the service.
- A test with `test.fail()` is a known defect of the service. It is reported as passed while the defect is there, and as failed when the defect is gone.

## Against a service that runs

```bash
cd e2e && BASE_URL=http://localhost:8080 SANDBOX_API_KEY=<admin key> npx playwright test --project=main
```

The service needs `SANDBOX_API_METRICS_ENABLED=true`, `SANDBOX_API_PROVISIONER_KEYS=provisioner-test` and `SANDBOX_RUNNER_MAX_INFLIGHT_PER_SANDBOX=16` for all tests to pass.
