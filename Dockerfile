# The image holds the whole service: the sandbox-service binary, the daemons
# it starts in the sandboxes, the tools sandboxes use (Python, Node), the
# template of a sandbox home and the runtime of the code sandboxes.
#
# linux/amd64 only: sandlock ships its native library for x86_64.

# =============================================================================
# Stage 1: Build the binaries
# =============================================================================
FROM golang:1.27-bookworm AS builder

# The Go wrapper in go.mod and the native library must be the same version.
ARG SANDLOCK_VERSION=v0.9.3
ARG SANDLOCK_SHA256=cd618c6c769528f1bd9217cde0594385ba03c038fa7db03a7fb82bf7beeb7015
ARG SANDLOCK_URL=https://github.com/multikernel/sandlock/releases/download/${SANDLOCK_VERSION}/sandlock-go-x86_64-unknown-linux-gnu.tar.gz

# The archive has libsandlock_ffi.so, its header and its pkg-config file under
# usr/local. sandlock.pc names that prefix, so it is unpacked at /.
RUN apt-get update && apt-get install -y --no-install-recommends pkg-config \
    && rm -rf /var/lib/apt/lists/* \
    && curl -fsSL --retry 5 --retry-all-errors --retry-delay 2 -o /tmp/sandlock.tar.gz "${SANDLOCK_URL}" \
    && echo "${SANDLOCK_SHA256}  /tmp/sandlock.tar.gz" | sha256sum -c - \
    && tar -C / -xzf /tmp/sandlock.tar.gz \
    && rm /tmp/sandlock.tar.gz

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

# The daemons run in the sandboxes, so they are static and have no sandlock
# code.
RUN CGO_ENABLED=1 go build -tags sandlock -o /out/sandbox-service ./cmd/sandbox-service \
    && CGO_ENABLED=0 go build -o /out/sandbox-daemon ./cmd/daemon \
    && CGO_ENABLED=0 go build -o /out/code-daemon ./cmd/code-daemon

# =============================================================================
# Stage 2: Service image
# =============================================================================
# Node >=26 is required by n8n v3. Debian bookworm's apt nodejs is still 18, so
# install the official Node 26 binary instead.
FROM debian:bookworm-slim

ARG NODE_VERSION=26.14.0
# From https://nodejs.org/dist/v${NODE_VERSION}/SHASUMS256.txt
ARG NODE_X64_SHA256=9d71dc178e15eb59247e7acfc863b1ad501d0c8feffbec81ff775d43cfb0e8f1

# build-essential and python3-dev are here because a sandbox has no root, so it
# cannot apt-get a compiler later. Source builds need one.
#
# xz-utils only untars the Node tarball below, but it stays in the image:
# build-essential needs it through dpkg-dev.
#
# tar uses --no-same-owner because the Node tarball keeps the uid of its build
# machine. For x64 26.14.0 that is 1000, the service user, which would make
# /usr/local writable for every sandbox.
# Use the newest tar 7 patch. npm still needs the tar 7 stream API.
RUN apt-get update && apt-get upgrade -y \
    && apt-get install -y --no-install-recommends \
    python3 \
    python3-venv \
    python3-dev \
    build-essential \
    ca-certificates \
    curl \
    ripgrep \
    tini \
    wget \
    xz-utils \
    && curl -fsSL --retry 5 --retry-all-errors --retry-delay 2 "https://nodejs.org/dist/v${NODE_VERSION}/node-v${NODE_VERSION}-linux-x64.tar.xz" \
         -o /tmp/node.tar.xz \
    && echo "${NODE_X64_SHA256}  /tmp/node.tar.xz" | sha256sum -c - \
    && tar -xJf /tmp/node.tar.xz -C /usr/local --strip-components=1 --no-same-owner \
    && rm /tmp/node.tar.xz \
    && npm install -g npm@11.21.3 --cache /tmp/npm-cache \
    && npm install --prefix /tmp/npm-tar --ignore-scripts --cache /tmp/npm-cache tar@7.5.24 \
    && npm_modules="$(npm root -g)/npm/node_modules" \
    && rm -rf "${npm_modules}/tar" \
    && mv /tmp/npm-tar/node_modules/tar "${npm_modules}/tar" \
    && mv /tmp/npm-tar/node_modules "${npm_modules}/tar/node_modules" \
    && node -v && npm -v \
    && npm install -g typescript@7.1.1-rc --cache /tmp/npm-cache \
    && tsc --version \
    && rm -rf /tmp/npm-tar /tmp/npm-cache \
    && apt-get autoremove -y \
    && rm -rf /var/lib/apt/lists/*

# The service and all sandboxes run as this user. Landlock, not the user,
# keeps a sandbox out of the files of the service and of other sandboxes.
RUN groupadd --gid 1000 user && useradd --uid 1000 --gid 1000 --no-create-home --shell /bin/sh user

# The container runs with no-new-privileges, which makes setuid binaries
# inert. Clearing the bits keeps that true without the flag.
RUN find / -xdev -perm /6000 -type f -exec chmod ug-s {} +

COPY --from=builder /usr/local/lib/libsandlock_ffi.so /usr/local/lib/libsandlock_ffi.so
RUN ldconfig
COPY --from=builder /out/sandbox-service /out/sandbox-daemon /out/code-daemon /usr/local/bin/

# The runtime of the code sandboxes and its packages. Root owns them: every
# code sandbox runs this code, so no sandbox and not the service can change
# it.
COPY code-runtime/ /opt/sandbox/code-runtime/
RUN cd /opt/sandbox/code-runtime/n8n-js \
    && npm ci --omit=dev --ignore-scripts --cache /tmp/npm-cache \
    && rm -rf /tmp/npm-cache /root/.npm \
    && chmod -R go-w /opt/sandbox/code-runtime

# /opt/sandbox/template is copied into the home of each new sandbox. The data
# dir holds the database and the sandboxes; mount a volume there.
RUN mkdir -p /opt/sandbox/template /var/lib/sandbox \
    && chown 1000:1000 /opt/sandbox/template /var/lib/sandbox

USER 1000:1000
WORKDIR /opt/sandbox/template

# Install roots a sandbox owns, because root owns /usr/local: a global npm
# install needs its own prefix, and pip needs a venv to get past Debian's
# externally-managed marker. The service rewrites the template path in the
# venv scripts and in .npmrc when it copies the template.
#
# ensurepip seeds pip 23.0.1, which builds an sdist the legacy setup.py way,
# and an outdated setuptools 66.1.1. The venv gets both at the versions pinned
# and hashed in sandbox-venv/requirements.txt instead.
# --only-binary refuses the sdist, which would run code to build.
COPY --chown=1000:1000 sandbox-venv/requirements.txt /tmp/pip-requirements.txt
RUN python3 -m venv venv \
    && venv/bin/pip install --no-cache-dir --quiet --require-hashes --only-binary :all: \
         -r /tmp/pip-requirements.txt \
    && rm /tmp/pip-requirements.txt \
    && mkdir -p .npm-global/bin

RUN mkdir -p workspace/src workspace/chunks workspace/node-types
# sandbox-workspace/.npmrc only governs how the lock file is resolved; drop it
# so it does not apply to npm installs run inside the sandbox.
COPY --chown=1000:1000 sandbox-workspace/ workspace/
# An isolated deployment has no registry for a sandbox, and the n8n client runs
# npm install on the first use. Preinstall the package versions that the n8n
# instance asks for, so that install changes nothing. An empty version keeps
# the version of sandbox-workspace/package.json.
ARG N8N_WORKFLOW_SDK_VERSION=
ARG N8N_TSX_VERSION=
ARG N8N_TYPESCRIPT_VERSION=
RUN cd workspace \
    && set -- \
    && if [ -n "${N8N_WORKFLOW_SDK_VERSION}" ]; then set -- "$@" "@n8n/workflow-sdk@${N8N_WORKFLOW_SDK_VERSION}"; fi \
    && if [ -n "${N8N_TSX_VERSION}" ]; then set -- "$@" "tsx@${N8N_TSX_VERSION}"; fi \
    && if [ -n "${N8N_TYPESCRIPT_VERSION}" ]; then set -- "$@" "typescript@${N8N_TYPESCRIPT_VERSION}"; fi \
    && if [ "$#" -gt 0 ]; then \
         npm install --save-exact --ignore-scripts --no-audit --no-fund \
           "$@" --cache /tmp/npm-cache; \
       else \
         npm ci --ignore-scripts --cache /tmp/npm-cache; \
       fi \
    && rm -rf .npmrc /tmp/npm-cache

WORKDIR /var/lib/sandbox

ENV SANDBOX_API_LISTEN_ADDR=:8080
ENV SANDBOX_API_DATA_DIR=/var/lib/sandbox
ENV SANDBOX_API_CODE_SANDBOXES_ENABLED=true
ENV SANDBOX_RUNNER_CODE_SANDBOXES_ENABLED=true

EXPOSE 8080
VOLUME /var/lib/sandbox

# tini is PID 1: it reaps the processes of a sandbox that outlive their parent.
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/sandbox-service"]
