# n8n Sandlock Service

Isolated, on-demand execution environments behind a REST API, in one container. Each sandbox is a process tree confined with [sandlock](https://github.com/multikernel/sandlock) (Landlock and seccomp), with a small HTTP daemon inside that runs commands and handles files. The service needs no container runtime, no root and no privileges.

This is a fork of the [n8n Sandbox Service](https://github.com/n8n-io/n8n-sandbox-service). It keeps the client REST API and the TypeScript SDK. The service is one process with an SQLite database. The differences for a client are in [docs/connect-n8n.md](docs/connect-n8n.md#differences-from-the-upstream-service).

## Get started

| I want to… | Read |
| --- | --- |
| Run it on a Linux host | [docs/quickstart-linux.md](docs/quickstart-linux.md) |
| Know how sandboxes are confined and what that does not cover | [docs/sandlock.md](docs/sandlock.md) |
| Configure it | [docs/configuration.md](docs/configuration.md) · [docs/limits.md](docs/limits.md) |
| Call the API | [docs/API.md](docs/API.md) · [TypeScript SDK](sdk/README.md) |
| Connect n8n | [docs/connect-n8n.md](docs/connect-n8n.md) |
| Build and test | [AGENTS.md](AGENTS.md) |

The full index is in [docs/README.md](docs/README.md).

## Requirements

- Linux on x86_64 with kernel 6.12 or newer (Landlock ABI 6).
- Docker 24 or newer with Compose.

## License

Source under the [Sustainable Use License](LICENSE.md).
