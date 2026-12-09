# Documentation

## Getting started

- [Quickstart: Linux](quickstart-linux.md) — run the service with Docker Compose
- [Connect n8n](connect-n8n.md) — settings, differences from the upstream service, how to see what n8n calls

## Reference

- [Sandlock runtime](sandlock.md) — how a sandbox is confined, its files, network and limits, what is not covered
- [Configuration](configuration.md) — the environment variables
- [REST API](API.md) — endpoints, API keys and tenants, errors
- [Limits](limits.md) — the limits that clients and operators reach
- [Observability](observability.md) — log events, trace ids and metrics
- [TypeScript SDK](https://github.com/MiXaiLL76/n8n-sandlock-service/blob/main/sdk/README.md) — client library

## Development

- [AGENTS.md](https://github.com/MiXaiLL76/n8n-sandlock-service/blob/main/AGENTS.md) — checks to run after a change, conventions
- [Development](development.md) — the sandlock library, tests with real sandboxes, the service with no Docker
- [Upstream](upstream.md) — the upstream commit that the fork holds, how to take a new upstream release
- [End-to-end tests](https://github.com/MiXaiLL76/n8n-sandlock-service/blob/main/e2e/README.md)
- [Playground](https://github.com/MiXaiLL76/n8n-sandlock-service/blob/main/playground/README.md) — browser UI to try the API
