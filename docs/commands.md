# Command reference

`paragit mcp [--repo DIRECTORY] [--root WORKSPACE-ROOT] [--config OWNER-CONFIG-FILE] [--max-lanes N] [--reserve-mib N] [--tool-timeout DURATION] [--allow-share-target DIRECTORY ...]` starts the local stdio [MCP server](mcp.md). It uses protocol messages on stdin/stdout, not CLI `--json`. Every option below can instead be set once in the [settings file](settings.md) (for example `PARAGIT_TOOL_TIMEOUT=20m`); a flag overrides it. `--tool-timeout` sets the per-call deadline (default 2m, allowed 10s to 24h). Tools accept explicit repository/root scope. Without `--repo`, the default root is a storage parent with a separate directory per repository. With `--repo`, the existing exact root remains the default. Owner configuration requires a default repository; ordinary CLI commands retain their contracts.

Run `paragit --help` for syntax. Flags can appear before or after positional arguments. Values can use `--flag value` or `--flag=value`. Boolean flags do not accept `=true` or `=false`.

## Context and output

| Option | Purpose |
| --- | --- |
| `--repo DIRECTORY` | Original Git checkout or linked Git worktree |
| `--root DIRECTORY` | Workspace storage outside every Git checkout; `--work-root` is an alias |
| `--workspace DIRECTORY` | Read an existing lane's recorded context |
| `--path-style STYLE` | How paths are written in the answer: `auto` (the form you used), `native`, `wsl` (`/mnt/c/...`) or `windows` (`C:\...`). Also `PARAGIT_PATH_STYLE`; see [paths](wsl.md#path-forms) |
| `--name NAME` | Explicit lane name. For an existing-lane command in a lane, it must match the current lane |
| `--json` | One schema-versioned JSON object on stdout |
| `--dry-run` | Plan a mutation without changing state, refs, files or logs |

Inside a lane, repository, root and name are inferred. Commands for existing lanes accept an omitted name, the matching positional name, or matching `--name`. Run from the main checkout to target a different lane. For `expand`, use `--project` with a positional lane name or use `--name` to avoid ambiguity with project operands. Relative source paths use `/` on every platform. Shell quotes are still required around values containing spaces.

Dry-run is candidate planning, not an apply token. Applying re-reads and validates current state. A create dry-run requires a destination name that is not already registered or present; use an unused temporary name for a later preflight. It will not inspect or replace an existing lane. Sync dry-run does not create temporary files to predict text-merge outcomes. Read-only commands are already non-mutating.

## Commands

| Command | Behaviour |
| --- | --- |
| `create NAME` | Create from committed source with `--branch`, `--profile`, repeated `--project`, `--all`, explicit `--config`, `--agent TOOL` (whose instruction files the lane serves; repeat or comma-separate), `--git` (standalone local `.git` with no remotes), `--allow-temp-root` or `--dry-run`. `--json` reports how many files the plan covers (`plan.fileCount`) and leaves the names out, which on a large repository would be a quarter of a megabyte; `--include-files` lists them. `expand` and `sync` follow the same rule |
| `expand NAME PATH...` | Add projects/paths; repeated `--project` is also accepted |
| `status NAME` | Show local source changes and durable conflicts; report shared-input warnings |
| `path NAME` | Print where a lane lives and nothing else, from the registry alone (no Git, no scan), so a script can `cd "$(paragit path NAME)"` before every build or test. Exit 3 for an unknown or unfinished lane, with nothing on stdout. Inside a lane the name can be omitted |
| `storage NAME` | Read-only disk cost of one lane by file identity: source, likely build output, bytes shared with files outside the lane, largest directories, and the volume's hard-link and block-clone capability. Not a quota. See [measuring a lane](storage.md#measuring-a-lane) |
| `sync NAME` | Reconcile the saved selection with the locally resolved upstream ref |
| `resolve NAME PATH` | Resolve one token-bound conflict with exactly one content choice |
| `merge NAME` | Prepare a worktree-free review receipt by default, or an unstaged separate review worktree with `--worktree`; `--no-commit` is a compatibility alias. `--json` leaves out the per-file inventory (`review.files`, megabytes on a large repository) unless `--include-files` is given |
| `merge NAME --commit` | Requires `--approve`, `--review` and `--message` |
| `batch-review LANE ...` | Combine ordered lane deltas against `--branch REF` into one candidate commit (worktree-free by default, or detached review worktree with `--worktree`); accepts `--from-file` conflict resolutions and `--dry-run` |
| `batch-land BATCH-ID` | Fast-forward the checked-out target branch to a prepared batch candidate commit; requires `--approve` |
| `batch-recover BATCH-ID` | Complete an interrupted `batch-review` (`preparing`) or record a confirmed `batch-land` |
| `batch-prune [BATCH-ID ...] [--all]` | Remove landed or explicitly chosen batch receipts and unpin their candidate commits (`--dry-run` previews); refuses while a materialized review worktree directory still exists on disk |
| `destroy NAME` | Remove a clean owned lane; `--force` explicitly permits discarding owned changes. Local-only files matching the owner's `destroy.discard` patterns (build output) never need `--force`. Standalone `--git` lanes with unexported commits, branches, tags, remotes, stashes or staged changes are refused (`unexported-local-commits`) unless `--force` is given. On a lane whose directory was deleted outside ParaGit it clears the registration and ParaGit's pins, deletes nothing else, and prints the `git worktree remove` command for each retained review. `destroy NAME --force` also discards a lane stuck in `creating`, `deleting`, or an unrecoverable `ready` state |
| `list` | List registered lanes with name, path, branch and phase (`ready`, `creating`, `deleting` or `missing`) |
| `discover` | Read committed project declarations; optional `--config` selects a local config |
| `solution NAME --solution FILE.sln` | Generate a `.slnf` beneath `.paragit/views` without rewriting the solution or running a build |
| `share NAME` | Requires `--path`, `--target`, `--dependency-identity` and `--trust-shared` |
| `unshare NAME --path PATH` | Remove one managed link, not its target |
| `content NAME TOKEN` | Read `--side base`, `local` or `upstream` in base64 chunks |
| `recover NAME` | Revalidate and resume a recorded incomplete operation. `--abandon-review` drops the receipt of a review whose preparation never finished and cannot be resumed (for example because someone edited it); it deletes no files and prints how to remove the leftover review. Only receipts still in `preparing` are affected |
| `settings` | Show every effective setting and its source (`--json` for machines). `--init` writes a commented `paragit.env` template to the per-user location, or to `--settings FILE`, and never overwrites; `--init --project-file` writes one for the current repository only. See [settings](settings.md) |
| `agent-context [NAME]` | Without a name, preview which untracked agent instruction files (rules, steering, prompts, skills) a new lane would receive, what was refused and why, and unrecognised candidate directories. With a lane name, show what a refresh would change; `--refresh` applies it (copies edited in the lane are kept); `--agent TOOL` previews or switches the tools a lane serves. See [agent context](agent-context.md) |
| `doctor` | Report the runtime, the Git program in use (and `PARAGIT_GIT` if set), the repository's line-ending and file-mode settings, and warnings such as a repository on a WSL Windows drive. Accepts `--repo` and `--root`; modifies nothing |
| `legacy --workspace DIRECTORY` | Read-only metadata inventory; no adoption, conversion or deletion |
| `version` | Show build version, platform and Go runtime |

`resolve` requires `--expect-conflict TOKEN`. Its content choices are `--use-local`, `--use-upstream`, `--delete` and `--from-file FILE`. `--expect-local SHA256` acknowledges a newer local content version when necessary.

`content` defaults to an offset of 0 and a limit of 65,536 bytes. Limits must be positive and no greater than 65,536. The response includes the complete version's SHA-256, total length and `nextOffset`; `-1` means the end. Hash validation requires assembling the complete content, not hashing one chunk.

## Environment

| Variable | Effect |
| --- | --- |
| Any `PARAGIT_*` key | Every setting in [settings](settings.md) can also be an environment variable; the flag beats the variable, the variable beats the settings file |
| `PARAGIT_GIT` | Path or name of the Git program to use instead of the first `git` on `PATH`. A value that does not resolve fails with `git-unavailable` rather than falling back. Useful under WSL when the checkout belongs to Windows Git |
| `PARAGIT_IO_WORKERS` | Number of concurrent file operations for bulk work (default: twice the CPU count, 4 to 16). `1` makes bulk operations strictly sequential for diagnosis |

Either platform's spelling of a path is accepted wherever a path is: the Windows build takes `/mnt/c/work/repo` as `C:\work\repo`, and the Linux build under WSL takes `C:\work\repo` (or a `\\wsl.localhost\<this distro>\...` share) as the matching `/mnt/c/...`. The answer uses the spelling you used. A path that cannot exist on this platform is refused with exit 2 and the reason: `wsl-path-unreachable` (a Windows build given a path inside WSL's own Linux filesystem, such as `/home/me/repo`) or `windows-path-on-posix` (a Linux build outside WSL or a macOS build given `C:\...`, or any build given another machine's share). See [paths](wsl.md#path-forms).

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | Completed successfully |
| 1 | Unresolved conflicts remain |
| 2 | Invalid command usage |
| 3 | Ownership, approval, busy, stale or another safety precondition blocks progress |
| 4 | No change was needed |
| 5 | Operational failure |

A JSON response includes `schemaVersion`, `exitCode` and `command`, plus relevant `workspace`, `changes`, `conflicts`, `review`, `content`, `plan`, `warnings` or `error` fields. Optional empty fields may be omitted. Do not parse human text for decisions. See the [response schema](../schema/response.schema.json).

The process exit code matches the JSON value when output succeeds. A broken output stream returns an operational failure instead of claiming a response was delivered.

## Compatibility

The Bash command names remain available. Safer semantics deliberately differ: snapshot-based source, review-first merge, token-bound resolution and ownership-checked deletion. Legacy create-time sharing flags are rejected with an explicit error; use `share` after creation. Old Bash metadata is never upgraded in place.
