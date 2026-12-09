#!/usr/bin/env bash
# Runs the end-to-end tests against the service in Docker Compose.
# See e2e/README.md for the variables.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PROJECT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

# docker compose reads these, here and in the tests. The project name and the
# port keep the run apart from a service that `make up` started.
export COMPOSE_PROJECT_NAME="${E2E_COMPOSE_PROJECT:-sandbox-e2e}"
export COMPOSE_FILE="$PROJECT_DIR/compose.yaml:$SCRIPT_DIR/compose.e2e.yaml"
export SANDBOX_PORT="${E2E_PORT:-18080}"
export SANDBOX_API_KEYS="test"
export E2E_PROVISIONER_KEY="provisioner-test"
export E2E_NET_DENY_EXEMPT="${E2E_NET_DENY_EXEMPT:-}"

# Every sandbox can read this directory at /shared.
SANDBOX_SHARED_DIR="$(mktemp -d)"
export SANDBOX_SHARED_DIR
# The user of the container must be able to read it.
chmod 755 "$SANDBOX_SHARED_DIR"
echo "e2e shared file" >"$SANDBOX_SHARED_DIR/marker.txt"

cleanup() {
	local exit_code=$?
	if [[ $exit_code -ne 0 ]]; then
		echo "=== Last lines of the service log ==="
		docker compose logs --no-log-prefix --tail 200 sandbox-service 2>&1 || true
	fi
	if [[ "${E2E_KEEP:-}" == "1" ]]; then
		echo "E2E_KEEP=1: the service stays. Remove it with:"
		echo "  docker compose -p $COMPOSE_PROJECT_NAME down -v"
		return
	fi
	echo "Removing the e2e service and its data..."
	docker compose down -v --timeout 20 >/dev/null 2>&1 || true
	rm -rf "$SANDBOX_SHARED_DIR"
}
trap cleanup EXIT

# Starts the service, or makes it again when its settings changed, and waits
# until it is healthy.
start_service() {
	docker compose up -d --wait --wait-timeout 180 "$@"
}

run_playwright() {
	BASE_URL="http://localhost:$SANDBOX_PORT" \
		SANDBOX_API_KEY="$SANDBOX_API_KEYS" \
		SANDBOX_API_PROVISIONER_KEY="$E2E_PROVISIONER_KEY" \
		E2E_COMPOSE=1 \
		npx playwright test --pass-with-no-tests "$@"
}

BUILD_ARGS=()
if [[ "${E2E_SKIP_BUILD:-}" != "1" ]]; then
	BUILD_ARGS=(--build)
	echo "Building the SDK..."
	make -C "$PROJECT_DIR" sdk-install sdk-build
fi

cd "$SCRIPT_DIR"
if [[ ! -f node_modules/@n8n/sandbox-client/dist/index.js ]]; then
	echo "Installing the test dependencies..."
	pnpm install --frozen-lockfile
fi

echo "Starting the service on port $SANDBOX_PORT (project $COMPOSE_PROJECT_NAME)..."
start_service ${BUILD_ARGS[@]+"${BUILD_ARGS[@]}"}

# A failure in one phase must not hide the result of the other.
status=0

echo "Running the e2e tests..."
run_playwright --project=main "$@" || status=$?

# The idle specs need short idle times, which stop the sandboxes of the other
# specs. They run in their own phase.
echo "Starting the service again with short idle times..."
export E2E_IDLE_STOP_AFTER="3s"
export E2E_IDLE_DELETE_AFTER="15s"
export E2E_IDLE_DELETE_SAFETY_BUFFER="2s"
export E2E_IDLE_SWEEP_INTERVAL="1s"
export E2E_ACTIVITY_WRITE_INTERVAL="1s"
start_service

echo "Running the idle e2e tests..."
E2E_IDLE=1 run_playwright --project=idle "$@" || status=$?

# Not `exit`: shellcheck v0.11.0 then reports the trap function as unused.
[[ "$status" -eq 0 ]]
