#!/bin/sh
# Smoke test against a deployed or local sandbox API.
#
# Uses SANDBOX_API_KEY as an admin key to mint a tenant API key, then runs
# create (ephemeral) → exec → home directory → resolv.conf → DNS → HTTPS →
# file write/read → bulk upload → delete with that tenant key (not the admin
# key). It then creates one sandbox with egress "public" (same checks) and one
# with egress "none" (direct IP, DNS and HTTPS must all be blocked while exec
# still works), and last a second default sandbox.
#
# Environment:
#   SANDBOX_API_BASE       — API base URL (required unless set in the env file)
#   SANDBOX_API_KEY        — admin X-Api-Key (required unless set in the env file)
#   SMOKE_ENV_FILE         — Env file to source (default: none)
#   SMOKE_DEV_ENV_FILE     — Alias for SMOKE_ENV_FILE (backward compatible)
#   SMOKE_ENV              — Load scripts/smoke-sandbox.<env>.env (e.g. dev, stage, prod)
#   SMOKE_SANDBOX_PROXY    — Proxy URL that the commands in a sandbox use to reach
#                            the internet. The service must allow its address
#                            (SANDBOX_SANDLOCK_NET_DENY_EXEMPT). With a proxy the
#                            DNS check is skipped: the proxy resolves the names.
#   SMOKE_VERBOSE          — Set to 1 to print full exec NDJSON streams
#   SMOKE_EXEC_TIMEOUT_MS  — Exec timeout in ms (default: 60000)
# `local` is not in POSIX, but every sh this runs under (dash, ash, bash) has it.
# shellcheck disable=SC3043
set -eu

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)"

if [ -n "${SMOKE_ENV:-}" ]; then
	PRESET_FILE="${SCRIPT_DIR}/smoke-sandbox.${SMOKE_ENV}.env"
	if [ -f "${PRESET_FILE}" ]; then
		SMOKE_ENV_FILE="${PRESET_FILE}"
	fi
fi

ENV_FILE="${SMOKE_ENV_FILE:-${SMOKE_DEV_ENV_FILE:-}}"
if [ -n "${ENV_FILE}" ] && [ -f "${ENV_FILE}" ]; then
	set -a
	# shellcheck disable=SC1090
	. "${ENV_FILE}"
	set +a
fi

BASE="${SANDBOX_API_BASE:-}"
ADMIN_KEY="${SANDBOX_API_KEY:-}"
KEY=""
TENANT_ID=""
EXEC_TIMEOUT_MS="${SMOKE_EXEC_TIMEOUT_MS:-60000}"
SANDBOX_PROXY="${SMOKE_SANDBOX_PROXY:-}"
# The API maps /home/user to the real home of the sandbox. A sandbox cannot
# write /tmp.
SMOKE_FILE_PATH="/home/user/n8n-sandbox-smoke.txt"
SMOKE_FILE_CONTENT="smoke-$(date -u +%Y%m%dT%H%M%SZ)"
SMOKE_ARCHIVE_DIR="/home/user/n8n-sandbox-smoke-archive"

if [ -z "${BASE}" ]; then
	echo "SANDBOX_API_BASE is required (set it directly or via SMOKE_ENV_FILE / SMOKE_ENV)" >&2
	exit 1
fi
if [ -z "${ADMIN_KEY}" ]; then
	echo "SANDBOX_API_KEY is required (set it directly or via SMOKE_ENV_FILE / SMOKE_ENV)" >&2
	exit 1
fi

if ! command -v curl >/dev/null 2>&1; then
	echo "curl is required" >&2
	exit 1
fi
if ! command -v jq >/dev/null 2>&1; then
	echo "jq is required" >&2
	exit 1
fi

CURL_COMMON="-fsS"
case "${BASE}" in
https://*)
	CURL_COMMON="${CURL_COMMON} --tlsv1.2 --http1.1"
	;;
# A local service: a proxy of the machine must not see the request or its key.
http://localhost* | http://127.0.0.1*)
	CURL_COMMON="${CURL_COMMON} --noproxy localhost,127.0.0.1"
	;;
esac

sid=""
sid2=""
# The run has SECTION_TOTAL sections. Each ends with a result and a time, which the
# summary lists.
SECTION_TOTAL=5
section_number=0
section_title=""
section_result="ok"
section_started=0
smoke_started="$(date +%s)"
summary_lines=""
summary_printed=0
nl='
'
# Colors: on a terminal, or with FORCE_COLOR when a wrapper pipes the output.
# NO_COLOR (https://no-color.org) turns them off.
color_bold=""
color_red=""
color_green=""
color_yellow=""
color_heading=""
color_gray=""
color_reset=""
color_on=0
if [ -n "${FORCE_COLOR:-}" ] && [ "${FORCE_COLOR}" != "0" ]; then
	color_on=1
elif [ -t 1 ] && [ -t 2 ] && [ "${TERM:-dumb}" != "dumb" ]; then
	color_on=1
fi
if [ "${color_on}" = "1" ] && [ -z "${NO_COLOR:-}" ]; then
	escape="$(printf '\033')"
	color_bold="${escape}[1m"
	color_red="${escape}[31m"
	color_green="${escape}[32m"
	color_yellow="${escape}[33m"
	color_heading="${escape}[94m"
	color_gray="${escape}[38;5;245m"
	color_reset="${escape}[0m"
fi
tmp_files=""
archive_src=""

cleanup() {
	local status=$? section_end=FAILED
	if [ "${status}" != "0" ]; then
		case "${status}" in
		129 | 130 | 143) section_end=interrupted ;;
		esac
		section_close "${section_end}"
		print_summary
	fi
	# Known IDs from this run (may be empty if interrupted mid-create).
	for cleanup_sid in ${sid} ${sid2}; do
		[ -n "${cleanup_sid}" ] || continue
		# shellcheck disable=SC2086
		curl ${CURL_COMMON} -o /dev/null -X DELETE "${BASE}/sandboxes/${cleanup_sid}" -H "X-Api-Key: ${KEY:-${ADMIN_KEY}}" >/dev/null 2>&1 || true
	done
	# Sweep any remaining sandboxes for this tenant (e.g. create returned on
	# server but sid was never assigned locally) so tenant delete is not 409.
	if [ -n "${KEY}" ]; then
		list_json="$(
			# shellcheck disable=SC2086
			curl ${CURL_COMMON} "${BASE}/sandboxes" -H "X-Api-Key: ${KEY}" 2>/dev/null || true
		)"
		ids="$(printf '%s' "${list_json}" | jq -r '.[].id // empty' 2>/dev/null || true)"
		for cleanup_sid in ${ids}; do
			[ -n "${cleanup_sid}" ] || continue
			# shellcheck disable=SC2086
			curl ${CURL_COMMON} -o /dev/null -X DELETE "${BASE}/sandboxes/${cleanup_sid}" -H "X-Api-Key: ${KEY}" >/dev/null 2>&1 || true
		done
	fi
	if [ -n "${TENANT_ID}" ]; then
		# shellcheck disable=SC2086
		curl ${CURL_COMMON} -o /dev/null -X DELETE "${BASE}/admin/tenants/${TENANT_ID}" -H "X-Api-Key: ${ADMIN_KEY}" >/dev/null 2>&1 || true
	fi
	if [ -n "${tmp_files}" ]; then
		# shellcheck disable=SC2086
		rm -f ${tmp_files}
	fi
	if [ -n "${archive_src}" ]; then
		rm -rf "${archive_src}"
	fi
}
trap cleanup EXIT
# Signals end the run; cleanup then runs once, from the EXIT trap.
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

step() {
	printf '%s==>%s %s\n' "${color_bold}" "${color_reset}" "$*"
}

fail() {
	printf '%ssmoke failed%s: %s%s\n' "${color_red}" "${section_title:+ in section ${section_number}/${SECTION_TOTAL} (${section_title})}" "$*" "${color_reset}" >&2
	exit 1
}

# Starts a section: closes the one before and prints a heading.
section() {
	section_close
	section_number=$((section_number + 1))
	section_title="$1"
	section_result="ok"
	section_started="$(date +%s)"
	printf '\n%s%s[%s/%s] %s%s\n' "${color_bold}" "${color_heading}" "${section_number}" "${SECTION_TOTAL}" "${section_title}" "${color_reset}"
}

# Adds the open section to the summary, with its result (or the one given) and time.
section_close() {
	local result="${1:-${section_result}}" result_color

	[ -n "${section_title}" ] || return 0
	case "${result}" in
	ok) result_color="${color_green}" ;;
	skipped | interrupted) result_color="${color_yellow}" ;;
	*) result_color="${color_red}" ;;
	esac
	summary_lines="${summary_lines}$(printf '    %s. %-16s %s%-12s%s %s%ss%s' "${section_number}" "${section_title}" "${result_color}" "${result}" "${color_reset}" "${color_gray}" "$(($(date +%s) - section_started))" "${color_reset}")${nl}"
	section_title=""
}

print_summary() {
	[ "${summary_printed}" = "0" ] || return 0
	summary_printed=1
	printf '\n%s==> summary%s\n%s    %stotal: %ss%s\n' "${color_bold}" "${color_reset}" "${summary_lines}" "${color_gray}" "$(($(date +%s) - smoke_started))" "${color_reset}"
}

api_curl() {
	# shellcheck disable=SC2086
	curl ${CURL_COMMON} "$@" -H "X-Api-Key: ${KEY}"
}

api_json() {
	# shellcheck disable=SC2086
	curl ${CURL_COMMON} "$@" -H "X-Api-Key: ${KEY}" -H "Content-Type: application/json"
}

exec_exit_code() {
	local out="$1"
	jq -se 'map(select(.type=="exit")) | last | .exit_code // -1' "${out}"
}

exec_stdout() {
	local out="$1"
	jq -rse 'map(select(.type=="stdout")) | map(.data) | join("")' "${out}"
}

trim_output() {
	printf '%s' "$1" | tr -d '\r\n' | sed 's/^[[:space:]]*//;s/[[:space:]]*$//'
}

print_exec_verbose() {
	local out="$1"
	if [ "${SMOKE_VERBOSE:-0}" != "1" ]; then
		return 0
	fi
	while IFS= read -r line || [ -n "${line}" ]; do
		[ -z "${line}" ] && continue
		printf '%s\n' "${line}" | jq .
	done <"${out}"
}

# The body of an exec request. The service gives a command no proxy variables,
# so the request carries them.
exec_body() {
	jq -cn --arg command "$1" --argjson timeout "${EXEC_TIMEOUT_MS}" --arg proxy "${SANDBOX_PROXY}" '
		{command: $command, timeout_ms: $timeout} +
		(if $proxy == "" then {} else
			{env: {http_proxy: $proxy, https_proxy: $proxy, HTTP_PROXY: $proxy, HTTPS_PROXY: $proxy}}
		end)'
}

assert_exec() {
	local label="$1"
	local command="$2"
	local want_exit="${3:-0}"
	local target_sid="${4:-$sid}"
	local out
	local got_exit got_stdout
	local attempt=0

	# Not in a subshell: tmp_files must record the file.
	out="$(mktemp)"
	tmp_files="${tmp_files} ${out}"
	got_exit=""
	while [ "${attempt}" -lt 5 ]; do
		attempt=$((attempt + 1))
		if api_json -N -X POST "${BASE}/sandboxes/${target_sid}/executions" \
			-d "$(exec_body "${command}")" >"${out}" &&
			jq -se 'map(select(.type=="exit")) | length > 0' "${out}" >/dev/null 2>&1; then
			got_exit="$(trim_output "$(exec_exit_code "${out}")")"
			if [ "${got_exit}" = "${want_exit}" ]; then
				break
			fi
		fi
		sleep 2
	done

	print_exec_verbose "${out}"

	if [ "${got_exit:-}" != "${want_exit}" ]; then
		fail "${label}: exit ${got_exit:-<missing>}, want ${want_exit}"
	fi

	got_stdout="$(exec_stdout "${out}")"
	printf '    %s: %sok%s' "${label}" "${color_green}" "${color_reset}"
	if [ -n "${got_stdout}" ]; then
		printf ' %s(%s)%s' "${color_gray}" "$(printf '%s' "${got_stdout}" | tr '\n' ' ' | sed 's/  */ /g' | sed 's/ $//')" "${color_reset}"
	fi
	printf '\n'
}

create_sandbox() {
	local label="$1"
	# Optional egress mode; omitted from the request when empty, in which case
	# the API default (public) is expected back.
	local egress="${2:-}"
	local body='{"ephemeral":true}'
	local create_json="" attempt=0 new_sid="" ephemeral="" got_egress=""

	if [ -n "${egress}" ]; then
		body="{\"ephemeral\":true,\"egress\":\"${egress}\"}"
	fi

	printf '%s==>%s %s\n' "${color_bold}" "${color_reset}" "${label}" >&2
	while [ "${attempt}" -lt 5 ]; do
		attempt=$((attempt + 1))
		if create_json="$(api_json -X POST "${BASE}/sandboxes" -d "${body}" 2>/dev/null)"; then
			break
		fi
		sleep 2
	done
	if [ -z "${create_json}" ]; then
		fail "${label}: request failed after retries"
	fi
	new_sid="$(printf '%s' "${create_json}" | jq -r .id)"
	if [ -z "${new_sid}" ] || [ "${new_sid}" = "null" ]; then
		fail "${label}: missing id"
	fi
	ephemeral="$(printf '%s' "${create_json}" | jq -r .ephemeral)"
	if [ "${ephemeral}" != "true" ]; then
		fail "${label}: ephemeral ${ephemeral:-<missing>}, want true"
	fi
	got_egress="$(printf '%s' "${create_json}" | jq -r .egress)"
	if [ "${got_egress}" != "${egress:-public}" ]; then
		fail "${label}: egress ${got_egress:-<missing>}, want ${egress:-public}"
	fi
	printf '    %ssandbox_id: %s (ephemeral, egress: %s)%s\n' "${color_gray}" "${new_sid}" "${got_egress}" "${color_reset}" >&2
	printf '%s' "${new_sid}"
}

delete_sandbox() {
	local target_sid="$1"
	local label="$2"
	local http_code=""

	step "${label}"
	http_code="$(trim_output "$(api_curl -o /dev/null -w "%{http_code}" -X DELETE "${BASE}/sandboxes/${target_sid}")")"
	if [ "${http_code}" != "204" ]; then
		fail "${label}: HTTP ${http_code}, want 204"
	fi
	printf '    delete: %s\n' "${http_code}"
	if [ "${target_sid}" = "${sid}" ]; then
		sid=""
	fi
	if [ "${target_sid}" = "${sid2}" ]; then
		sid2=""
	fi
}

write_file() {
	local path="$1"
	local content="$2"
	local target_sid="${3:-$sid}"
	local http_code

	http_code="$(trim_output "$(
		printf '%s' "${content}" | api_curl -o /dev/null -w "%{http_code}" -X PUT \
			"${BASE}/sandboxes/${target_sid}/files?path=${path}" \
			-H "Content-Type: application/octet-stream" \
			--data-binary @-
	)")"
	if [ "${http_code}" != "200" ]; then
		fail "file write ${path}: HTTP ${http_code}, want 200"
	fi
}

read_file() {
	local path="$1"
	local target_sid="${2:-$sid}"
	api_curl "${BASE}/sandboxes/${target_sid}/files/content?path=${path}"
}

# Uploads two files as one gzipped tar, one of them in directories the archive
# does not list, and reads both back.
assert_archive_upload() {
	local target_sid="$1"
	local dest="$2"
	local names="top.txt nested/dir/file.txt"
	local name archive resp http_code got want downloaded want_files=0 want_bytes=0

	archive="$(mktemp)"
	resp="$(mktemp)"
	tmp_files="${tmp_files} ${archive} ${resp}"
	archive_src="$(mktemp -d)"
	mkdir -p "${archive_src}/nested/dir"
	for name in ${names}; do
		printf '%s' "${SMOKE_FILE_CONTENT} ${name}" >"${archive_src}/${name}"
		want_files=$((want_files + 1))
		want_bytes=$((want_bytes + $(wc -c <"${archive_src}/${name}")))
	done
	# COPYFILE_DISABLE keeps macOS tar from adding a ._ entry per file.
	# shellcheck disable=SC2086
	COPYFILE_DISABLE=1 tar -czf "${archive}" -C "${archive_src}" ${names}
	rm -rf "${archive_src}"
	archive_src=""

	http_code="$(trim_output "$(
		api_curl -o "${resp}" -w "%{http_code}" -X POST \
			"${BASE}/sandboxes/${target_sid}/files/archive?path=${dest}" \
			-H "Content-Type: application/gzip" \
			--data-binary "@${archive}"
	)")"
	if [ "${http_code}" != "200" ]; then
		fail "bulk upload: HTTP ${http_code}, want 200"
	fi
	got="$(jq -c '{files, bytes}' "${resp}" 2>/dev/null || true)"
	want="{\"files\":${want_files},\"bytes\":${want_bytes}}"
	if [ "${got}" != "${want}" ]; then
		fail "bulk upload: response ${got:-<not JSON>}, want ${want}"
	fi

	for name in ${names}; do
		downloaded="$(read_file "${dest}/${name}" "${target_sid}")" ||
			fail "bulk upload: read ${dest}/${name} failed"
		if [ "${downloaded}" != "${SMOKE_FILE_CONTENT} ${name}" ]; then
			fail "bulk upload: ${dest}/${name} read back as ${downloaded:-<empty>}"
		fi
	done
	printf '    bulk upload: %sok%s %s(%s files, %s bytes)%s\n' "${color_green}" "${color_reset}" "${color_gray}" "${want_files}" "${want_bytes}" "${color_reset}"
}

run_core_guest_checks() {
	local target_sid="$1"
	local prefix="${2:-}"

	assert_exec "${prefix}warm-up" "true" 0 "${target_sid}"
	assert_exec "${prefix}exec echo" "echo hello world" 0 "${target_sid}"
	# ~, $HOME and /home/user in the command must be the same directory.
	assert_exec "${prefix}home directory" "test \"\$HOME\" = \"\$(cd /home/user && pwd)\" && test -d ~/workspace" 0 "${target_sid}"
	assert_exec "${prefix}resolv.conf" "grep -E '^nameserver ' /etc/resolv.conf" 0 "${target_sid}"
	if [ -z "${SANDBOX_PROXY}" ]; then
		assert_exec "${prefix}dns resolve" "getent ahostsv4 example.com | head -1 | awk '{print \$1}'" 0 "${target_sid}"
	else
		printf '    %sdns resolve: %sskipped%s %s(the proxy resolves the names)%s\n' "${prefix}" "${color_yellow}" "${color_reset}" "${color_gray}" "${color_reset}"
	fi
	assert_exec "${prefix}https example.com" "curl -fsSL -o /dev/null --max-time 20 https://example.com/" 0 "${target_sid}"
}

# A sealed sandbox must still answer exec, but reach nothing outside: a public
# address dialled directly (independent of DNS and of a proxy), DNS itself, and
# a name over HTTPS. Each probe is inverted so exit 0 means "blocked", which is
# what assert_exec retries towards.
run_no_egress_guest_checks() {
	local target_sid="$1"
	local prefix="${2:-}"

	assert_exec "${prefix}exec still works" "echo sealed" 0 "${target_sid}"
	assert_exec "${prefix}direct ip blocked" "! curl --noproxy '*' -s -o /dev/null --connect-timeout 3 http://1.1.1.1:80/" 0 "${target_sid}"
	assert_exec "${prefix}dns blocked" "! getent ahostsv4 example.com >/dev/null" 0 "${target_sid}"
	assert_exec "${prefix}https blocked" "! curl -s -o /dev/null --max-time 10 https://example.com/" 0 "${target_sid}"
}

section "Setup"
step "healthz"
# shellcheck disable=SC2086
curl ${CURL_COMMON} "${BASE}/healthz" >/dev/null

step "mint tenant API key (admin key)"
tenant_json="$(
	# shellcheck disable=SC2086
	curl ${CURL_COMMON} -X POST "${BASE}/admin/tenants" \
		-H "X-Api-Key: ${ADMIN_KEY}" \
		-H "Content-Type: application/json" \
		-d "{\"name\":\"smoke-$(date -u +%Y%m%dT%H%M%SZ)\"}"
)"
TENANT_ID="$(printf '%s' "${tenant_json}" | jq -r .tenant.id)"
KEY="$(printf '%s' "${tenant_json}" | jq -r .key.api_key)"
if [ -z "${TENANT_ID}" ] || [ "${TENANT_ID}" = "null" ] || [ -z "${KEY}" ] || [ "${KEY}" = "null" ]; then
	fail "mint tenant: missing tenant.id or key.api_key (${tenant_json})"
fi
printf '    %stenant_id: %s%s\n' "${color_gray}" "${TENANT_ID}" "${color_reset}"
printf '    %susing tenant API key for sandbox create/exec/delete%s\n' "${color_gray}" "${color_reset}"

section "Default sandbox"
sid="$(create_sandbox "create sandbox (tenant key)")"
run_core_guest_checks "${sid}"

step "file write/read"
write_file "${SMOKE_FILE_PATH}" "${SMOKE_FILE_CONTENT}"
downloaded="$(read_file "${SMOKE_FILE_PATH}")"
if [ "${downloaded}" != "${SMOKE_FILE_CONTENT}" ]; then
	fail "file read mismatch (got ${downloaded:-<empty>})"
fi
printf '    file write/read: %sok%s\n' "${color_green}" "${color_reset}"

assert_exec "exec reads uploaded file" "cat ${SMOKE_FILE_PATH}"

step "bulk upload (files/archive)"
assert_archive_upload "${sid}" "${SMOKE_ARCHIVE_DIR}"

delete_sandbox "${sid}" "delete sandbox"

section "Egress public"
sid="$(create_sandbox "create sandbox (egress: public)" public)"
run_core_guest_checks "${sid}" "egress public: "
delete_sandbox "${sid}" "delete sandbox (egress: public)"

section "Egress none"
sid="$(create_sandbox "create sandbox (egress: none)" none)"
run_no_egress_guest_checks "${sid}" "egress none: "
delete_sandbox "${sid}" "delete sandbox (egress: none)"

section "Second sandbox"
sid2="$(create_sandbox "create second sandbox")"
run_core_guest_checks "${sid2}" "second sandbox: "
delete_sandbox "${sid2}" "delete second sandbox"

section_close
print_summary
printf '%s==> smoke passed%s\n' "${color_green}" "${color_reset}"
