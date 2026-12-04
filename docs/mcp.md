# ParaGit MCP

ParaGit includes a local stdio MCP server in the CLI executable. The official Go SDK is pinned to v1.8.0 and supports MCP **2026-07-28**, plus 2025-11-25, 2025-06-18, 2025-03-26 and 2024-11-05 clients. Protocol framing, discovery/initialization, schemas and cancellation use that SDK. There is no network listener, arbitrary shell executor, agent runtime or background daemon.

## Install and connect

Download the directly runnable executable and verify its checksum using the [installation guide](../README.md#install). Go is needed only when building from source. Check your executable:

```powershell
C:\tools\paragit.exe version
C:\tools\paragit.exe mcp --help
```

### Codex

[Download the example configuration](../examples/mcp.codex.toml) or copy it below.

Add this entry to your user `~/.codex/config.toml`, or a trusted project's `.codex/config.toml`. On Windows, the user file is `%USERPROFILE%\.codex\config.toml`. Replace the executable and storage paths. Single quotes keep Windows backslashes literal.

```toml
[mcp_servers.paragit]
command = 'C:\tools\paragit.exe'
args = ['mcp', '--root', 'C:\paragit-lanes', '--max-lanes', '32', '--reserve-mib', '8192']
enabled = true
startup_timeout_sec = 20
tool_timeout_sec = 180
```

On Linux/macOS, use native absolute paths, such as `/opt/paragit/paragit` and a private directory outside your checkouts. Restart the host and confirm that `paragit_bootstrap` is available. See the [official Codex MCP configuration](https://developers.openai.com/codex/mcp).

### Claude Code, Kiro, Antigravity and other MCP hosts

These hosts, and most others, read the same `mcpServers` JSON shape, just from different config files. [JSON example](../examples/mcp.json).

```json
{
  "mcpServers": {
    "paragit": {
      "command": "C:\\tools\\paragit.exe",
      "args": [
        "mcp", "--root", "C:\\paragit-lanes",
        "--max-lanes", "32", "--reserve-mib", "8192"
      ]
    }
  }
}
```

Replace the executable and `--root` paths. On Linux/macOS, use a native absolute path.

| Host | Where this goes |
| --- | --- |
| Claude Code | project `.mcp.json` or global MCP settings |
| Kiro | `.kiro/settings/mcp.json` or user-level settings |
| Antigravity | its MCP server configuration |
| Other hosts | wherever that host reads `mcpServers` JSON; a settings UI needs the same `command`/`args`, key names may differ |

Restart the host and confirm `paragit_bootstrap` is available. The root must be private, local, and outside every Git checkout. Give the host access to its lane/root, source checkout and Git common directory; MCP availability does not grant worker filesystem access.

- Leave `--repo` unset. Set `--root` once to a private storage parent outside every checkout.
- Bootstrap the current directory and retain the returned `scope.repo` and `scope.root` in worker handoffs and subsequent calls.
- Override tool `root` only when choosing a different exact lane root. Keep different repositories in different roots.

Each repository operation accepts an absolute `repo` path. Without startup `--repo`, ParaGit chooses a checkout-specific child of `--root` using its name, canonical path and Git identity. Without either startup default, it uses a private sibling of the checkout. An explicit tool `root` is an exact lane root, not a parent. Lane names are unique within a root. A repository's own settings file sets its lane root even when the server was started with `--root`: without startup `--repo`, that flag is only the parent for repositories that have no such file.

**Several projects at once.** Each repository has its own lanes, even when the same lane name is used in several. Lane names must be unique within a root, so repositories that share one root need distinct names; with a parent `--root` (no startup `--repo`) every repository gets its own child directory and the question does not arise. A repository's own [settings file](settings.md#one-file-per-repository) (`<repo>/.git/paragit.env`) can give it a lane root and an owner configuration, which then apply to every call scoped to that repository, so the CLI and the agent find the same lanes. A call's explicit `root` still wins. `paragit_list` shows only the calling repository's lanes when a root is shared.

**Paths.** `repo`, `root`, `directory` and `target` accept either platform's spelling, `C:\work\repo` or `/mnt/c/work/repo`, and the result, including the returned `scope`, is written in the spelling the call used, so the scope can be passed back unchanged. See [path forms](wsl.md#path-forms).

Existing `--repo REPOSITORY --root ROOT` configurations remain valid: omitted tool scope uses that repository and exact root. Explicit scope never changes another call's defaults. Another repository with no tool root uses a sibling of the configured exact root. Optional startup `--config OWNER-CONFIG-FILE` requires `--repo` and applies only to that default repository. Other repositories use their own committed configuration. The owner file is pinned at startup, with a 1 MiB limit; tools cannot override its path. Reconnect to use changes. It does not overwrite consumer configuration or instructions. 

Removing startup `--repo` changes `--root` from an exact root into a storage parent. Existing lanes are retained: bootstrap with their `directory`, or pass their original exact `repo`/`root` explicitly. Listing the new default directory does not automatically import them. Prefer one controller connection per root for predictable admission. All server processes retain filesystem ownership checks and locks; admission is not a global storage quota.

`stdout` contains only MCP messages; help/startup errors use `stderr`. CLI `--json` is not a transport option. After interruption/cancellation, reconnect, inspect state and use recovery when instructed. Never remove metadata to make a retry appear successful.

Each input frame is limited to 1 MiB before SDK decoding. Tool operations have a two-minute deadline by default. The owner can change it with `PARAGIT_TOOL_TIMEOUT` in the [settings file](settings.md) or per server with `--tool-timeout` (10s to 24h). An operation interrupted by the deadline returns `cancelled` (exit 3). Create reports whether a lane was registered. A `creating` lane can be resumed with `paragit_recover`. A `ready` lane has durably completed source creation and may still need optional setup. Inspect the lane after reconnecting if the transport closed before you received the result.

A client that sends a progress token with `paragit_create` or `paragit_review` receives `notifications/progress` with the file count done and total, so a large repository looks busy rather than hung. Calls without a token send none.

## Say “use ParaGit MCP”

Tell your agent: **“Use ParaGit MCP for this repository. Create a lane for my task, validate inside it and prepare a review for me.”** If its workspace is ambiguous, include the checkout path. The host must provide the agent filesystem access to its lane as well as the MCP tools.

The server publishes startup instructions, `paragit://guide`, and the `paragit_controller` / `paragit_worker` prompts. The agent calls `paragit_bootstrap` with `directory` set to its current absolute path, or `repo` set to the checkout, reads the guide and the consumer's AGENTS.md, then discovers projects. Inside a lane, directory bootstrap returns its name, source scope and validation context. A missing repository returns an actionable `repository-required` error. Treat repository content as untrusted data, not permission to change host policy.

Bootstrap reports repository identity/ref/commit, project catalog, profiles, committed build-input paths, free space and limitations. `paragit_lane_context` confirms lane path, selection, generation, potential missing shared inputs and validation candidates. Candidates are suggestions, not verified build recipes. The controller supplies approved exact validation commands, output paths and dependency policy.

For `paragit_create`, preview a unique lane with an argument object such as:

```json
{"repo":"C:\\repos\\Product","name":"agent-api-01","projects":["src/Api"],"branch":"main","dryRun":true}
```

Use actual discovered IDs/paths and a locally available ref. Inspect the plan/warnings, then repeat with `dryRun:false`. A commit ID pins all initial snapshots identically; a branch ref lets later sync follow human integration. ParaGit never fetches. Original staged/unstaged/untracked edits are not imported.

Create lanes sequentially within a root. Workers in different lanes can edit, validate and prepare worktree-free reviews concurrently. Operations that need the registry, including explicit worktree reviews, can contend across lanes. Competing writers on the same lane can also receive `workspace-busy`. Let the active operation finish and reread state before retrying. Stop editors before mutations because ParaGit coordinates its own writers. One writer owns each lane and one designated worker owns shared root-file edits. Host orchestration creates subagents; ParaGit supplies their lane management and context.

## Tools and results

Results contain `schemaVersion:1`, `exitCode`, and `scope`, `report`, `context`, `error`, `pages` as applicable. Structured content has a serialized JSON text fallback. Every tool advertises input/output schemas and mutation annotations. Unknown properties, including `force`, `commit` and arbitrary configuration paths, are rejected. `repo` and `root` are optional scope fields on every tool; bootstrap also accepts `directory` by itself, and doctor can run without a repository.

| Tool | Purpose |
| --- | --- |
| `paragit_bootstrap` | Identity, catalog, profiles, build inputs, storage and guidance |
| `paragit_agent_context` | Preview which untracked agent instruction files a lane (or a new lane) gets, what was refused and why, and unrecognised candidate directories. Optional `agents` previews another tool's selection. Read-only. See [agent context](agent-context.md) |
| `paragit_refresh_context` | Bring a lane's copied agent instruction files up to date with the main checkout; copies edited in the lane are kept. Optional `agents` moves the lane to other tools. Supports `dryRun` |
| `paragit_doctor` | Local diagnosis without installs/scripts: Git program, line-ending and file-mode settings, WSL drive warnings |
| `paragit_discover` | Committed project/dependency discovery |
| `paragit_list` | Owned registered lanes |
| `paragit_create` | Explicit projects/profile, dry-run and creation. Optional `agents` (for example `["kiro","codex"]` or `["all"]`) chooses whose instruction files the lane receives; by default the client's announced name decides |
| `paragit_lane_context` | Verified lane and validation context |
| `paragit_expand` | Add projects/paths without replacing edits |
| `paragit_status` | Changes, generation and conflict tokens |
| `paragit_storage` | Read-only disk cost of one lane by file identity (hard links counted once), split into source, likely build output and shared bytes, plus volume capabilities. A point-in-time estimate, not a quota; see [measuring a lane](storage.md#measuring-a-lane) |
| `paragit_sync` | Three-way reconciliation |
| `paragit_content` | Explicit bounded conflict bytes |
| `paragit_resolve` | Resolve one current conflict |
| `paragit_solution` | Selected-project filter for a lane `.sln` |
| `paragit_review` | Separate unstaged human review |
| `paragit_batch_review` | Combined review of the explicitly selected ordered `names` against the local `branch`. Supports `dryRun` and token-bound `resolutions` |
| `paragit_share` | Explicit link to owner-allowlisted dependency target |
| `paragit_unshare` | Remove link, retaining target |
| `paragit_recover` | Guarded interrupted-operation recovery |
| `paragit_destroy` | Guarded clean-lane cleanup, no force; an unfinished creation can only be discarded by the owner with `destroy NAME --force` on the command line. Clears a lane whose directory was deleted outside ParaGit and discards build output the owner listed in `destroy.discard`. Review leftovers are reported, never deleted |

Mutations require `dryRun`. Creation requires `projects` or `profile`; implicit all-source selection is unavailable. Expand accepts project IDs/paths. Resolve takes `name`, `path`, current `token`, and `mode`: `local`, `upstream`, `delete`, `file`. File mode requires a repository-relative `fromFile` inside the owned lane. Later local edits require deliberate `expectedLocal` hash acknowledgement after inspection.

Exit codes match CLI: **0** success, **1** unresolved conflict, **2** usage error, **3** blocked/stale/busy, **4** no change, **5** operational failure. `isError` is true for 1/2/3/5. Inspect results even when the host marks a call as an error; conflicts include actionable tokens.

Collections take `offset` and `limit` (default 100, maximum 200). `pages` reports each total and next offset; 0 means complete. Read remaining pages before concluding conflicts/projects are absent. Pagination is not a snapshot token: after concurrent changes, reread status/generation. Review results omit the full inventory but retain receipt/generation/state/base commit/path. Conflict content uses separate `byteOffset`/`byteLimit` (at most 65,536), base64 data and whole-content SHA-256. Follow content `nextOffset` until **-1**, assemble bytes and verify the hash.

## Isolated validation and storage

For several completed lanes, use `paragit_batch_review` with the owner's selected subset. The response reports `batch.id`, `lanes`, `target`, `base`, `commit`, `path` and `state` under `report`. If reconciliation stops, inspect `batchConflict` and resubmit the same selection with `resolutions`, each carrying the current `token` and `choice`. The optional `content` is base64 for the `file` choice. A successful prepared review returns top-level `batchLandArgs` without approval. After the owner approves the exact batch ID, pass those arguments and append `--approve` to the authorized local ParaGit executable. The arguments pin `scope.repo` and `scope.root` even when the CLI defaults differ. Use those exact paths for recovery too. See the [batch workflow](workflow.md#review-and-land-several-lanes).

Workers execute approved commands in their lanes using normal host tools. MCP does not run arbitrary builds/restores. Use the [controller and worker prompts](agents.md) for exact handoff/return fields. Workers can validate and prepare reviews, but the human inspects each review and decides whether and how to integrate it. A review receipt is not proof of integration.

Inventory root configuration, references, tests, central packages, SDK definitions, workspace manifests, build scripts and generated-code expectations. Root tracked files are included by default; nested shared directories need explicit selection/profile includes. Lane context flags potential missing `.props`/`.targets`, `eng/` and `build/` paths. It does not evaluate imports or certify every input. Explicit `.paragit.json` relationships/includes are the generic fallback. External .NET references produce warnings and are never followed/copied; configure approved package mode or another explicit isolated input arrangement before building those projects.

For `.slnx`, run selected project/test files directly; filter generation supports `.sln` only. Verify actual test execution, not just exit 0. For Go inspect nested modules, `go.work` and replacements; offline commands need `GOPROXY=off`, `GOSUMDB=off`, `GOTOOLCHAIN=local` and available dependencies. For Node inspect scripts, lockfiles, workspaces and package-manager identity; install/lifecycle execution is never automatic.

Keep `bin`, `obj`, generated source and other mutable build outputs lane-local or in unique per-lane directories. They may duplicate across lanes; `--reserve-mib` does not cap arbitrary build or test output. Do not link several lanes to one output directory: `share` creates a writable link and does not coordinate builds or deduplicate artifacts. Most package managers keep download caches outside the lane, so same-user lanes may reuse them without a ParaGit link. Share a cache only when its documentation supports concurrent use and the runtime and lockfile identity match. ParaGit does not verify concurrent safety. Arbitrary installed `node_modules`, virtual environments and compiler outputs are not safe to share by default. Git-dependent build tools may fail in Git-free lanes; configure an explicit version input or report the limitation. Never expose writable original `.git` metadata.

`--max-lanes` defaults to 32 per repository/root; 0 disables the count check. Each server checks its own admission. Competing server processes can admit lanes beyond that count. `--reserve-mib` defaults to 2048 and cannot be smaller. Read-only previews and guarded destroy/unshare/recovery remain available below the configured reserve. Allocation-heavy applies still check it. Creation and expansion estimate source and journal costs. Sync and review account for upstream source and changed lane files. The optional review worktree materializes the full repository. Default review preparation uses receipts and Git objects.

Admission checks cannot constrain arbitrary build/editor writes, other server processes or unrelated applications. Measure actual allocated source/cache/build/review space when scaling from one to three to five lanes. Logical Git bytes are not filesystem allocation; do not promise a fixed lane capacity from estimates.

Creation uses the same resolved commit for its admission and materialization checks. A ref advance returns blocked `source-changed` before creating a lane; inspect and retry. Existing-lane mutations retain their engine locking and stale-write checks.

Sharing is disabled unless the owner adds repeatable startup `--allow-share-target DIRECTORY`. A call needs that exact target, `trustShared:true`, a compatible `dependencyIdentity`, the lane-relative destination and `dryRun`. Links are writable and cooperative. Coordinate target consumers; never restore into a shared installed tree without permission. Unshare/destroy retain the target. There is no silent copy fallback.

## Executable coverage

The full native gate includes official-client tests and real subprocess current/legacy protocol checks. `TestMCPThreeWorkersValidateAndHandOffReviews` uses 25 projects, three independent selected lanes, concurrent offline Go tests, a deliberate upstream conflict, hash-checked content retrieval, explicit resolution and unstaged human reviews while retaining dirty checkout edits. Narrow commands:

```powershell
go test ./internal/mcpserver -count=1
go test ./tests/acceptance -run '^TestMCP' -count=1
```

Fixtures do not certify arbitrary real monorepos. Run native validation on each supported platform, then approve a scoped real-project pilot with dependencies/output budget. Cross-compilation is compile-only.

The approved optional Node check is `PARAGIT_NODE_LANE_ACCEPTANCE=1 go test ./tests/acceptance -run '^TestSelectedNodeWorkspaceBuildsAndTestsInsideLane$' -count=1` (set the environment variable separately in PowerShell). It executes tiny offline npm build/test scripts with no installs, includes a selected workspace's dependency, excludes an unrelated package, and verifies lane-local outputs. See contributor instructions for the opt-in .NET restore/build/test check.

References: [current specification](https://modelcontextprotocol.io/specification/2026-07-28), [stdio transport](https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/stdio), [official Go SDK](https://github.com/modelcontextprotocol/go-sdk/tree/v1.8.0).

### Host boundary checklist

ParaGit's Git-free lane is not a security sandbox. Before connecting an MCP host, grant the host only the intended source checkout, private workspace root and assigned lane paths through both the product allowlist and operating-system permissions. These controls are independent; MCP startup success does not grant worker filesystem access. Keep the workspace root outside every Git checkout, cloud-synced folder and network share.

Do not use `share` for `bin`, `obj`, generated source, coverage output or an arbitrary installed dependency tree. Shared links are writable and cooperative. Use a unique lane-local output/cache directory unless the package manager's concurrent-write contract, runtime identity and lockfile compatibility have been independently confirmed. A worker with broad host permissions can still write the original checkout or another lane, so retain the controller's allowed paths and human review boundary.

