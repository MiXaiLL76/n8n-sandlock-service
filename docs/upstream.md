# Upstream

This service is a fork of [n8n-io/n8n-sandbox-service](https://github.com/n8n-io/n8n-sandbox-service). It has no git history in common with the upstream repository: changes come in as patches. This file records the upstream commit that the fork holds.

## Current base

| | |
|---|---|
| Upstream commit | `a91b3a3` — `service: release v1.19.0 (#446)` |
| Upstream tag | `service/v1.19.0` (the SDK tag before it is `sdk/v1.7.0`) |
| Date of the update | 2026-12-22 |

All upstream commits up to this one are in the fork or are in the list of skipped commits below.

## History

| Date | Upstream commit | Upstream tag | Branch |
|---|---|---|---|
| 2026-12-03 | `caaac57e` | after `sdk/v1.5.0`, `service/v1.17.0` | `orig-n8n-sandbox` (the first import) |
| 2026-12-09 | `172bca3c` | `sdk/v1.6.0` | `update/v1.6.0` |
| 2026-12-22 | `a91b3a3` | `service/v1.19.0`, `sdk/v1.7.0` | `update/v1.19.0` |

## Update to `service/v1.19.0`

Range: `172bca3c..a91b3a3`, 20 commits.

Taken:

| Upstream commit | Change |
|---|---|
| `7d00b0a` | The code daemon keeps the output files of a finished task until they expire (`CODE_DAEMON_OUTPUT_TTL`, `CODE_DAEMON_MAX_RETAINED_OUTPUT_BYTES`). A `DELETE` of a finished task removes them. Changed in the fork: when there is no room, the daemon removes the oldest files (upstream fails the new task with `output_limit`), and a daemon removes the task directories of the daemon before it at its start (`internal/codedaemon/leftovers.go`). |
| `a36318f`, `d290605` | `GET /code/sandboxes/{id}/tasks/{taskId}/outputs/{path}`. |
| `365e8e8` | A failed create of a code sandbox is not shared with a create that has other settings. |
| `d26f799` | The create of a code sandbox checks `SANDBOX_API_CODE_MAX_*` and returns `limits`. In the fork, `limits.maxConcurrency` is the value of the request, because the fork applies it, and the memory maximum of the API follows `SANDBOX_RUNNER_CODE_MAX_MEMORY_MB`. |
| `3249959`, `2c6502e`, `cbad71a`, `a5a92d7` | SDK 1.7.0: `downloadCodeTaskOutput`, `deleteCodeTaskOutputs`, `limits`, the abort signal of `listSharedVolumes`. |
| `0f77fc5` | `golang.org/x/sys` 0.51.0 and `modernc.org/sqlite` 1.64.0. The other modules of the commit are not in the fork. |

Skipped, because the fork does not have the code:

| Upstream commit | Change |
|---|---|
| `e002add`, `709b782`, `5e74e72` | The runtime volume of a code sandbox. The fork has the runtimes in the image, so a create never answers `422`. |
| `366fce7` | The owner of a runner cordon. |
| `538f8a7` | The code base image. |
| `a008dba`, `4a3d564`, `abeb20e`, `1242147` | The chart, Firecracker, the upstream e2e setup, a volume test. |
| `87abc39`, `a91b3a3` | Version bumps of the service and the chart. |

## How to update

Git writes of a fetch can fail on a network share. Do the comparison in a clone on a local disk.

1. Clone the upstream repository and add this repository as a second source:

   ```sh
   git clone https://github.com/n8n-io/n8n-sandbox-service.git upstream
   cd upstream
   git fetch <path of this repository> main:fork-main
   ```

2. List the new commits. `<base>` is the commit in [Current base](#current-base), `<target>` is the new tag:

   ```sh
   git log --oneline --reverse <base>..<target>
   ```

3. For each commit, see which of its files the fork has. For a file that the fork changed, merge the whole range with `git merge-file <fork file> <file at base> <file at target>`: a patch of one commit does not apply there.

   ```sh
   git show --stat --format= <commit> | sed '$d' | while read -r file rest; do
     git cat-file -e "fork-main:$file" 2>/dev/null && echo "ours  $file" || echo "gone  $file"
   done
   ```

   Skip a commit when all its files are gone, or when it changes only what the fork removed (volumes, runners, gRPC, Postgres, the chart, Firecracker, the Docker runtime).

4. Apply the patch of a commit in this repository, on a new branch `update/<tag>`:

   ```sh
   git -C <upstream clone> show <commit> -- <files> | git apply --3way
   ```

   `sdk/src` and `sdk/test` are the same as upstream, so their patches apply with no change. `sdk/README.md`, `docs/` and the Go code are different: move a rejected hunk by hand.

5. Set `N8N_WORKFLOW_SDK_VERSION`, `N8N_TSX_VERSION` and `N8N_TYPESCRIPT_VERSION` to the versions of the n8n instance when you build the image ([connect-n8n.md](connect-n8n.md#n8n-with-no-way-to-the-npm-registry)). The versions in `sandbox-workspace/package.json` are only the defaults.

6. Run the checks of [AGENTS.md](https://github.com/MiXaiLL76/n8n-sandlock-service/blob/main/AGENTS.md).

7. Update [Current base](#current-base), add a row to [History](#history), and replace the section of the last update with the new lists of taken and skipped commits.
