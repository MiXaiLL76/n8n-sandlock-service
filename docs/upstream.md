# Upstream

This service is a fork of [n8n-io/n8n-sandbox-service](https://github.com/n8n-io/n8n-sandbox-service). It has no git history in common with the upstream repository: changes come in as patches. This file records the upstream commit that the fork holds.

## Current base

| | |
|---|---|
| Upstream commit | `172bca3ca4cc` — `sdk: release v1.6.0 (#433)` |
| Upstream tag | `sdk/v1.6.0` (the service tag before it is `service/v1.18.1`) |
| Date of the update | 2026-12-09 |

All upstream commits up to this one are in the fork or are in the list of skipped commits below.

## History

| Date | Upstream commit | Upstream tag | Branch |
|---|---|---|---|
| 2026-12-03 | `caaac57e` | after `sdk/v1.5.0`, `service/v1.17.0` | `orig-n8n-sandbox` (the first import) |
| 2026-12-09 | `172bca3c` | `sdk/v1.6.0` | `update/v1.6.0` |

## Update to `sdk/v1.6.0`

Range: `caaac57e..172bca3c`, 11 commits.

Taken:

| Upstream commit | Change |
|---|---|
| `3bd9a5e` | The file routes answer `400` for `EISDIR` and `ENOTDIR`. |
| `1ff8064`, `c137895`, `172bca3` | SDK 1.6.0: `retryAfterMs` in `SandboxServiceError`, the shared volume methods. |
| `f1ab17f` | `@n8n/workflow-sdk` 1.4.2 in `sandbox-workspace`. |

Skipped, because the fork does not have the code:

| Upstream commit | Change |
|---|---|
| `744efe7` | `SANDBOX_RUNNER_SANDBOX_KINDS` replaces `SANDBOX_RUNNER_CODE_SANDBOXES_ENABLED`. The fork keeps the old variable. |
| `8a2803d` | `SANDBOX_API_RUNNER_API_KEY` is required. The fork has no runner key. |
| `ca9cbf5` | The uid of the user in `Dockerfile.api`. |
| `f0daa1c` | The Docker runtime removes old sandbox images. |
| `f9bfd3e`, `70dce1e` | Version bumps of the service and the chart. |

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

3. For each commit, see which of its files the fork has:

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

5. Set `N8N_WORKFLOW_SDK_VERSION` to the version of the n8n instance when you build the image ([connect-n8n.md](connect-n8n.md#n8n-with-no-way-to-the-npm-registry)). The version in `sandbox-workspace/package.json` is only the default.

6. Run the checks of [AGENTS.md](https://github.com/MiXaiLL76/n8n-sandlock-service/blob/main/AGENTS.md).

7. Update [Current base](#current-base), add a row to [History](#history), and replace the section of the last update with the new lists of taken and skipped commits.
