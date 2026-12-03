# Documentation

## Getting started

- [Quickstart: Linux](quickstart-linux.md) — run the service with Docker Compose
- [Connect n8n](connect-n8n.md) — settings, differences from the upstream service, how to see what n8n calls

## Reference

- [Sandlock runtime](sandlock.md) — how a sandbox is confined, its files, network and limits, configuration, what is not covered
- [REST API](API.md) — endpoint reference and error contract
- [TypeScript SDK](../sdk/README.md) — client library

## Not yet updated for this fork

These documents describe the upstream service with Docker and Firecracker runners. Where they differ from [sandlock.md](sandlock.md), that document is correct.

- [Architecture](architecture.md)
- [Security model](security-model.md)
- [Configuration](configuration.md)
- [Limits](limits.md)
- [Observability](observability.md)
- [Development guide](development.md)
- [End-to-end tests](../e2e/README.md)
