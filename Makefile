SHELL := /bin/bash

MODULE  := github.com/mixaill76/n8n-sandlock-service
BINDIR  := bin

# The gofmt of the Go that go.mod selects. The go command switches to that
# version on its own; a gofmt found on PATH does not.
GOFMT = $(shell go env GOROOT)/bin/gofmt

SHELL_FILES := $(shell git ls-files '*.sh')

# lint reports only issues in code that changed since this revision. Set it
# empty to check all code: make lint LINT_BASE=
LINT_BASE ?= origin/main

.PHONY: all daemon code-daemon service code-runtime-test test test-sandlock clean docker fmt fmt-check vet lint shell-fmt shell-fmt-check shell-lint check-shell-files playground up down smoke sdk sdk-install sdk-build sdk-typecheck sdk-test sdk-fmt sdk-fmt-check sdk-lint

all: daemon code-daemon service

## fmt: Format all Go files.
fmt:
	$(GOFMT) -w .

## fmt-check: Check that all Go files are gofmt-formatted.
fmt-check:
	@unformatted=$$($(GOFMT) -l .); status=$$?; \
	if [ $$status -ne 0 ]; then \
		exit $$status; \
	fi; \
	if [ -n "$$unformatted" ]; then \
		echo "Files not formatted:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

# GOOS=linux: the service runs on Linux only, and some packages do not build
# for other systems.
## vet: Run go vet on all packages.
vet:
	GOOS=linux go vet ./...

## lint: Run golangci-lint on Go code changed since LINT_BASE (default origin/main).
lint:
	GOOS=linux golangci-lint run $(if $(LINT_BASE),--new-from-merge-base='$(LINT_BASE)') ./...

## shell-fmt: Format all shell scripts with shfmt.
shell-fmt: check-shell-files
	shfmt -w $(SHELL_FILES)

## shell-fmt-check: Check that all shell scripts are shfmt-formatted.
shell-fmt-check: check-shell-files
	shfmt -d $(SHELL_FILES)

## shell-lint: Run shellcheck on all shell scripts.
shell-lint: check-shell-files
	shellcheck -x $(SHELL_FILES)

# shfmt reads stdin when given no paths, so fail loudly instead of hanging.
check-shell-files:
	@test -n "$(SHELL_FILES)" || { echo "No shell files found; run from a git checkout."; exit 1; }

## daemon: Build the sandbox daemon (static, Linux).
daemon:
	CGO_ENABLED=0 GOOS=linux go build -o $(BINDIR)/sandbox-daemon ./cmd/daemon

## code-daemon: Build the daemon of the code sandboxes (static, Linux).
code-daemon:
	CGO_ENABLED=0 GOOS=linux go build -o $(BINDIR)/code-daemon ./cmd/code-daemon

# Without the sandlock tag the binary builds on any machine but cannot start a
# sandbox. The image builds it with the tag (see Dockerfile).
## service: Build the service without sandlock support (Linux). For a compile check.
service:
	CGO_ENABLED=0 GOOS=linux go build -o $(BINDIR)/sandbox-service ./cmd/sandbox-service

## playground: Start the playground UI (http://localhost:5173).
playground: sdk-install sdk-build
	cd playground && npm install && npm start

## code-runtime-test: Install the packages of the n8n-js runtime and run its tests.
code-runtime-test:
	cd code-runtime/n8n-js && npm ci --ignore-scripts && node --test

## test: Run all tests with the race detector. They start no sandbox.
test:
	go test -race ./...

# Needs Linux with Landlock ABI 6, cgo, and libsandlock_ffi.so with its
# pkg-config file under /usr/local (see Dockerfile). The sandbox tests build
# the daemon themselves. They skip when the kernel has no Landlock ABI 6. In
# Docker they need a container with --security-opt seccomp=unconfined.
## test-sandlock: Run all tests with sandlock support, sandbox tests included.
test-sandlock:
	CGO_ENABLED=1 go test -race -tags sandlock ./...

## clean: Remove compiled binaries.
clean:
	rm -rf $(BINDIR)

## docker: Build the service image for linux/amd64.
docker:
	docker buildx build --platform linux/amd64 \
		--build-arg HTTP_PROXY="$${HTTP_PROXY:-$${http_proxy:-}}" \
		--build-arg HTTPS_PROXY="$${HTTPS_PROXY:-$${https_proxy:-}}" \
		-t n8n-sandlock-service:latest --load .

## sdk: Install, build, typecheck, and test the SDK.
sdk: sdk-install sdk-build sdk-typecheck sdk-test

## sdk-install: Install SDK dependencies.
sdk-install:
	cd sdk && pnpm install

## sdk-build: Build the SDK.
sdk-build:
	cd sdk && pnpm build

## sdk-typecheck: Typecheck the SDK.
sdk-typecheck:
	cd sdk && pnpm typecheck

## sdk-test: Run SDK tests.
sdk-test:
	cd sdk && pnpm test

## sdk-fmt: Format SDK code with oxfmt.
sdk-fmt:
	cd sdk && pnpm fmt

## sdk-fmt-check: Check SDK code formatting.
sdk-fmt-check:
	cd sdk && pnpm fmt:check

## sdk-lint: Lint SDK code with oxlint.
sdk-lint:
	cd sdk && pnpm lint

# The local stack uses the API key "test", which scripts/smoke-local-sandbox.sh
# expects.
## up: Build the image and start the service with Compose.
up:
	SANDBOX_API_KEYS=$${SANDBOX_API_KEYS:-test} docker compose up -d --build

## down: Stop and remove the Compose service. The data volume stays.
down:
	SANDBOX_API_KEYS=$${SANDBOX_API_KEYS:-test} docker compose down

## smoke: Core API smoke test against the local Compose service.
smoke:
	sh scripts/smoke-local-sandbox.sh
