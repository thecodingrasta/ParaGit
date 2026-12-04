# ParaGit

**Give every developer and AI agent their own editable folder of the code, isolated from your main checkout.**

[![Native CI](https://github.com/thecodingrasta/paragit/actions/workflows/ci.yml/badge.svg)](https://github.com/thecodingrasta/paragit/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/thecodingrasta/paragit?include_prereleases)](https://github.com/thecodingrasta/paragit/releases)
[![Licence: GPL v3 or later](https://img.shields.io/badge/licence-GPLv3%2B-blue.svg)](LICENSE)
[![Go 1.27+](https://img.shields.io/badge/source-Go%201.27%2B-00ADD8.svg)](go.mod)
[![MCP](https://img.shields.io/badge/MCP-stdio-6750A4.svg)](docs/mcp.md)

ParaGit copies committed source files into an isolated working folder called a **lane**. By default, a lane has no `.git` folder at all, so neither an agent nor a script can switch branches, reset history, corrupt your index, or push changes. If you want local diff and commit tracking inside a lane, pass `--git` (`git: true` in MCP) to create a standalone local `.git` with no remotes and no link back to your main repository.

Edit, build, and run tests inside each lane. When work is ready, ParaGit reconciles upstream changes (`sync`), helps resolve any conflicts (`resolve`), prepares a worktree-free review by default (`merge` or `batch-review`), and lands only what you explicitly approve (`batch-land --approve`).

## Why ParaGit

Running multiple AI agents or parallel tasks inside one Git checkout causes branch conflicts, broken builds, and accidental `git reset` mistakes. Full `git clone` per worker wastes disk and time on large repositories, while `git worktree` still shares your main `.git` directory and locks branches.

ParaGit sits in between:

| | `git worktree` | ParaGit lane |
| --- | --- | --- |
| Contains `.git` | Yes, linked to main `.git` | No by default; optional standalone local `.git` with `--git` (never a worktree) |
| Branch locking | Cannot check out a branch used elsewhere | None, lanes are not linked checkouts |
| What gets copied | Entire repository tree | Only the projects and files you select |
| Review and landing | None built in | Worktree-free review by default (`--worktree` optional) and approved `batch-land` |
| Main repo impact | Can modify main refs, hooks, or repo state | Isolated from main `.git`; your dirty edits and staged index stay untouched |
| Best for | One trusted developer, one extra branch | Several workers, human or AI, working on one codebase at once |

Both tools copy selected source files and keep build outputs (`bin`, `obj`, `node_modules`) inside each working copy rather than deduplicating build artifacts. ParaGit saves disk and time through **project selection**: on a monorepo, each lane only materializes the projects a task needs.

## Install

Requires **Git 2.43 or newer**. Go is only needed when building from source.

1. Download your platform's `paragit` executable and `SHA256SUMS` from [Releases](https://github.com/thecodingrasta/paragit/releases).
2. Verify the checksum, then place `paragit` (or `paragit.exe`) on your `PATH`.
3. Run `paragit version` and `paragit doctor` to confirm your setup.

See [Install](docs/install.md) for per-platform checksum verification commands.

Building from source requires **Go 1.27.4 or newer**:

```sh
go run ./tools/dev setup
go run ./tools/dev build
```

The binary is built in `dist/`. Run `go run ./tools/dev install` to copy it to `GOBIN`/`GOPATH/bin`. Neither command modifies your `PATH`.

## Quick start (human developers)

Run from inside any Git repository with at least one commit (uncommitted work in your main checkout is ignored and left untouched):

```sh
paragit doctor
paragit create fix-parser --all
paragit status fix-parser
```

`create` prints the new lane's folder path (or run `paragit path fix-parser` in scripts). Open that folder, edit files, and run builds or tests normally.

Inside the lane folder (or anywhere with `--root` and the lane name):

```sh
paragit status
paragit sync
paragit merge
```

- `sync` pulls in local upstream commits from your main branch and flags any conflicts without overwriting your local edits.
- `resolve` lets you resolve token-bound conflicts with `--use-local`, `--use-upstream`, `--delete`, or `--from-file`.
- `merge` prepares a worktree-free review receipt by default (pass `--worktree` for an on-disk detached checkout, or `--commit --approve` to create a review commit).
- `destroy` removes clean lanes safely while protecting local edits, untracked/ignored files (unless listed in `destroy.discard`), and unexported commits in `--git` lanes.

See the [workflow guide](docs/workflow.md) and [command reference](docs/commands.md) for every flag and recovery command.

## Quick start (AI agents via MCP)

The same executable provides a local stdio MCP server (`21` tools) with no network listener and no extra install.

Add this block to your MCP host config (Codex uses TOML; see [MCP guide](docs/mcp.md#codex)):

```json
{
  "mcpServers": {
    "paragit": {
      "command": "C:\\tools\\paragit.exe",
      "args": ["mcp", "--root", "C:\\paragit-lanes", "--max-lanes", "32", "--reserve-mib", "8192"]
    }
  }
}
```

Replace the executable path and `--root` with a private directory outside any Git checkout (for example `/opt/paragit/paragit` and `~/paragit-lanes` on Linux/macOS). One server handles multiple repositories automatically.

| Host | Config file |
| --- | --- |
| Codex | `~/.codex/config.toml` ([TOML format](docs/mcp.md#codex)) |
| Claude Code | Project `.mcp.json` or global settings |
| Kiro | `.kiro/settings/mcp.json` or user settings |
| Antigravity | MCP server settings |
| Other hosts | Wherever the host reads `mcpServers` JSON |

Restart the host, then tell your agent:

> **"Use ParaGit MCP for this repository. Create a lane for my task, validate inside it, and prepare a review for me."**

MCP exposes read-only context, lane creation, status, sync, conflict inspection/resolution, review, and guarded cleanup, while never running arbitrary shell commands, force-destroying edits, or auto-landing commits onto your branch. See [MCP guide](docs/mcp.md) and [multi-agent prompts](docs/agents.md).

## Agent skills and plugins

ParaGit ships six canonical Agent Skills and native plugin adapters for Claude Code, Antigravity, Cursor, OpenCode, Kiro, and VS Code/Copilot, plus marketplace catalogs for Claude Code, Cursor, and GitHub Copilot. See the [Agent Plugin publication guide](docs/AGENT_PLUGIN_PUBLICATION.md).

From source:

```sh
go run ./tools/agentdist sync-skills
go run ./tools/agentdist validate
go run ./tools/agentdist package --output dist
```

## Review and land multiple lanes

Combine work from multiple parallel lanes into a single candidate commit on your target branch:

```sh
paragit batch-review api-fix search-fix ui-fix --branch main
paragit batch-land BATCH-ID --approve
paragit batch-prune --all
```

- `batch-review` combines the selected lane contributions in order without disturbing your working checkout (add `--worktree` if you want an on-disk folder to inspect).
- `batch-land --approve` fast-forwards the checked-out local branch only after explicit approval, leaving unrelated staged, unstaged, and untracked files intact.
- `batch-prune` cleans up landed batch receipts and unpins their `refs/paragit/*` commits once any materialized review worktree has been removed.
- `batch-recover` completes interrupted batch review preparation or records confirmed landings.

## Large repositories and polyglot builds

Select only what each task needs:

```sh
paragit discover
paragit create api-fix --project src/Api --project src/Api.Tests --dry-run
paragit create api-fix --project src/Api --project src/Api.Tests
```

- Narrow `--project` and `--profile` selections stream from repositories up to **1,000,000** tracked paths, while keeping materialized lanes and `--worktree` reviews bounded at **100,000** files.
- Commit a `.paragit.json` file for repeatable team profiles; see [configuration guide](docs/configuration.md) and [monorepo example](examples/monorepo.paragit.json).
- For `.NET` solutions, `paragit solution NAME --solution FILE.sln` generates a scoped `.slnf` filter under `.paragit/views` without rewriting the repository solution.
- Use `paragit share` / `paragit unshare` (with `--trust-shared` and `--dependency-identity`) to link approved external dependency directories, and `paragit storage NAME` to inspect actual on-disk allocation and hard-link/block-clone support.
- New lanes automatically receive a safe, filtered copy of untracked [agent instructions](docs/agent-context.md) (`AGENTS.md`, `CLAUDE.md`, `.cursor/rules`, `.kiro/steering`, etc.), manageable with `paragit agent-context`.

## Safety, recovery, and support

- **Workflow isolation, not an OS sandbox**: Lanes prevent accidental Git operations on your main checkout; use OS permissions and host sandboxes for security isolation.
- **Temporary-root protection**: ParaGit refuses to create lanes inside OS temp directories unless explicitly opted in with `--allow-temp-root` (`allowTempRoot: true` in MCP).
- **Crash recovery**: Interrupted `create`, `expand`, `sync`, `merge`, `destroy`, and `batch-review` operations write recovery journals and resume cleanly via `paragit recover` or `paragit batch-recover`.
- **Upfront refusals**: External Git filters (`filter=lfs`, `working-tree-encoding`, `ident`), submodules, unportable Windows/POSIX filenames, escaping symlinks, and files over `PARAGIT_MAX_FILE_MIB` (default 2 GiB; files over 64 MiB stream without buffering) are refused before creating anything ([troubleshooting](docs/troubleshooting.md#create-is-refused)).
- **Local filesystems**: Network shares and cloud-synced drives are unsupported. Under WSL, keep lane storage on the WSL filesystem (`PARAGIT_ROOT`) for fast I/O, or drive the Windows binary natively ([WSL guide](docs/wsl.md)).
- **Settings**: Store shared defaults (`PARAGIT_ROOT`, `PARAGIT_MAX_FILE_MIB`, `PARAGIT_TOOL_TIMEOUT`, `PARAGIT_AGENTS`, etc.) in one [settings file](docs/settings.md).

See [validation status](docs/validation.md), [SECURITY.md](SECURITY.md), [troubleshooting](docs/troubleshooting.md), and [SUPPORT.md](SUPPORT.md).

## Contribute

Bug reports, platform validation, and documentation improvements are welcome. Start with [CONTRIBUTING.md](CONTRIBUTING.md).

## Licence

[GNU GPL v3 or later](LICENSE). See [COPYRIGHT](COPYRIGHT) and [third-party notices](THIRD_PARTY_NOTICES.md). Release binary downloads include matching source archives.
