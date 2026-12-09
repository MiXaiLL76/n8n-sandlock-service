# Development

[AGENTS.md](https://github.com/MiXaiLL76/n8n-sandlock-service/blob/main/AGENTS.md) lists the checks to run after a change. This page tells how to get the sandlock library for `make test-sandlock` and how to run the service with no Docker.

The service builds and runs on Linux only (x86_64, Landlock ABI 6). On other systems `make vet` and `make lint` still work.

## The sandlock library

`make test-sandlock` and a build with the `sandlock` tag need `libsandlock_ffi.so`, its header and its pkg-config file. The version and the checksum are in `Dockerfile` (`SANDLOCK_VERSION`, `SANDLOCK_SHA256`).

```bash
curl -fsSL -o /tmp/sandlock.tar.gz \
  "https://github.com/multikernel/sandlock/releases/download/${SANDLOCK_VERSION}/sandlock-go-x86_64-unknown-linux-gnu.tar.gz"
echo "${SANDLOCK_SHA256}  /tmp/sandlock.tar.gz" | sha256sum -c -
```

With root, unpack it at `/` (the files go to `/usr/local`):

```bash
sudo tar -C / -xzf /tmp/sandlock.tar.gz && sudo ldconfig
```

With no root, unpack it into a directory of your own and point cgo to it:

```bash
S=$HOME/sandlock && mkdir -p "$S" && tar -C "$S" -xzf /tmp/sandlock.tar.gz
export CGO_CFLAGS="-I$S/usr/local/include"
export CGO_LDFLAGS="-L$S/usr/local/lib -lsandlock_ffi"
export PKG_CONFIG=/bin/true
export LD_LIBRARY_PATH="$S/usr/local/lib"
```

## Tests with real sandboxes

```bash
make test-sandlock
```

The tests in `internal/sandlock` and `internal/runner/runtime/sandlock` start real sandboxes. They build the daemons and make the home template themselves, and need no network and no root. They are skipped when the kernel has no Landlock ABI 6. They fail when Landlock is there and a sandbox cannot start, for example under the default seccomp profile of Docker.

On a host with Docker and no Go, run them in a container. `$S` is the directory of the library from above:

```bash
mkdir -p "$HOME/.cache/sandlock-go"
docker run --rm --user "$(id -u):$(id -g)" --security-opt seccomp=unconfined \
  -e HOME=/cache/home -e GOCACHE=/cache/build -e GOMODCACHE=/cache/mod -e GOFLAGS=-buildvcs=false \
  -e HTTP_PROXY="${http_proxy:-}" -e HTTPS_PROXY="${https_proxy:-}" \
  -v "$HOME/.cache/sandlock-go:/cache" \
  -v "$S/usr/local/lib/libsandlock_ffi.so:/usr/local/lib/libsandlock_ffi.so:ro" \
  -v "$S/usr/local/include/sandlock.h:/usr/local/include/sandlock.h:ro" \
  -v "$S/usr/local/lib/pkgconfig/sandlock.pc:/usr/local/lib/pkgconfig/sandlock.pc:ro" \
  -v "$PWD:/src" -w /src \
  golang:1.27-bookworm bash -c 'mkdir -p "$HOME" && make test-sandlock'
```

## Run the service with no Docker

Do not run it as root. Build the binaries, with the library installed as above:

```bash
make daemon code-daemon
CGO_ENABLED=1 go build -tags sandlock -o bin/sandbox-service ./cmd/sandbox-service
```

Make the home template, as `Dockerfile` does for the image. This needs `python3` with `venv`, Node 26 and npm:

```bash
REPO=$PWD
T=$HOME/sandbox-template && mkdir -p "$T" && cd "$T"
python3 -m venv venv
venv/bin/pip install --require-hashes --only-binary :all: -r "$REPO/sandbox-venv/requirements.txt"
mkdir -p .npm-global/bin workspace/src workspace/chunks workspace/node-types
cp -r "$REPO/sandbox-workspace/." workspace/
(cd workspace && npm ci --ignore-scripts && rm .npmrc)
cd "$REPO"
```

A sandbox must be able to read the daemon binary. Put it into a directory and give that directory to the sandboxes:

```bash
mkdir -p "$HOME/sandbox-data" "$HOME/sandbox-bin" && cp bin/sandbox-daemon "$HOME/sandbox-bin/"
export SANDBOX_API_KEYS=test
export SANDBOX_API_DATA_DIR=$HOME/sandbox-data
export SANDBOX_SANDLOCK_TEMPLATE_DIR=$HOME/sandbox-template
export SANDBOX_SANDLOCK_DAEMON_PATH=$HOME/sandbox-bin/sandbox-daemon
export SANDBOX_SANDLOCK_READABLE_PATHS=$HOME/sandbox-bin
export SANDBOX_API_LOG_LEVEL=debug
bin/sandbox-service
```

The log shows `sandlock runtime ready` and then `api listening`. If the service exits, the event `sandbox service failed` names the reason. Code sandboxes are off outside the image. To turn them on, set the variables in [configuration.md](configuration.md#code-sandboxes).

## Checks against a service that runs

| Check | Command |
| --- | --- |
| Client API, route by route | `python3 scripts/api-check.py http://localhost:8080 <admin key>` |
| Code sandboxes, with tasks in the n8n format | `python3 scripts/code-check.py http://localhost:8080 <admin key>` |
| Smoke test of the service of `make up` | `make smoke` |
| End-to-end tests | [e2e/README.md](https://github.com/MiXaiLL76/n8n-sandlock-service/blob/main/e2e/README.md) |

## CI/CD

GitHub Actions runs the Go, SDK and code runtime checks on pull requests, pushes
to `main` and version tags. It builds and scans the Linux amd64 service image
and publishes it to `ghcr.io/mixaill76/n8n-sandlock-service` after a successful
scan on `main` and on version tags. Builds from `main` carry the `latest` tag.

The image uses TypeScript 7.1.1 RC for its updated Go toolchain and patches
npm's bundled tar to 7.5.24. npm still needs the tar 7 stream API. Trivy
excludes CVE-2025-47273 for the setuptools
version listed in pip's vendor manifest. The build checks that pip's wheel
omits the affected `package_index.py` module.

Documentation changes build the site from `docs/` with Zensical. To enable
deployment from `main`, set **Settings → Pages → Source** to **GitHub Actions**.
To build the site locally, run `python -m pip install -r requirements-docs.txt`
and `zensical build --clean` from the repository root.

Install the local Git hooks with `python -m pip install pre-commit==4.6.2`
and `pre-commit install`. CI runs the same hooks across all tracked files.
