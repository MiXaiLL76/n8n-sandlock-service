# Quickstart: Linux

Run the whole service as one container on a Linux host.

## Prerequisites

- Linux on x86_64 with kernel 6.12 or newer. Landlock must be in the active security modules:

  ```bash
  cat /sys/kernel/security/lsm    # the list must contain "landlock"
  uname -r
  ```

- Docker 24 or newer with Compose.

The service needs no privileged container, no extra container runtime and no access to the Docker socket.

## Start the service

```bash
git clone https://github.com/MiXaiLL76/n8n-sandlock-service.git
cd n8n-sandlock-service
export SANDBOX_API_KEYS="$(openssl rand -hex 32)"
docker compose up -d --build
curl http://localhost:8080/healthz
```

The first build downloads the sandlock library, Node and the packages of the sandbox home, and takes some minutes.

The service is on port 8080 of the host. Set `SANDBOX_PORT` for another port.

If the host cannot confine sandboxes, the container exits at startup and its log names the reason:

```bash
docker compose logs sandbox-service
```

## Try it

```bash
API=http://localhost:8080
ID=$(curl -s -X POST "$API/sandboxes" -H "X-Api-Key: $SANDBOX_API_KEYS" -H 'Content-Type: application/json' -d '{}' | sed 's/.*"id":"\([^"]*\)".*/\1/')
curl -s -X POST "$API/sandboxes/$ID/executions" -H "X-Api-Key: $SANDBOX_API_KEYS" \
  -H 'Content-Type: application/json' -d '{"command":"python3 --version && node --version"}'
curl -s -X DELETE "$API/sandboxes/$ID" -H "X-Api-Key: $SANDBOX_API_KEYS"
```

## Data

The volume `sandbox-data` at `/var/lib/sandbox` holds the database (`api.db`) and one directory for each sandbox (`sandboxes/<id>`). The files of a sandbox stay when the container restarts. Its processes do not: the next request starts the sandbox again.

## Limits of the container

`compose.yaml` sets a memory limit and a process limit for the container. They cap the service and all sandboxes together. Set `SANDBOX_MEMORY_LIMIT` and `SANDBOX_PIDS_LIMIT` to change them. The limits of one sandbox are in [sandlock.md](sandlock.md#limits).

## TLS

The service listens on plain HTTP. Put a reverse proxy with TLS in front of it when clients are not on the same host.

## Next steps

- [Sandlock runtime](sandlock.md) — confinement, configuration and what is not covered
- [REST API](API.md)
