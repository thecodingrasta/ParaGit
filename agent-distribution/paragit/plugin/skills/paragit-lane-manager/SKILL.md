---
name: paragit-lane-manager
description: Discover repository projects and create, inspect, or expand explicitly scoped ParaGit lanes for independent tasks. Use when a task needs an isolated Git-free source copy or coordinated writers.
license: GPL-3.0-or-later
---

# ParaGit Lane Manager

MCP hosts may prefix tool names with the server name. Match the ParaGit tool by its full suffix; for example, OpenCode adds the server name to `paragit_bootstrap`.

Use ParaGit's existing MCP tools first. ParaGit creates plain folders from committed source; it does not run agents, builds, restores, or arbitrary shell commands. A lane is not a security sandbox.

## Discover and select

1. Call `paragit_bootstrap` for the current absolute checkout path. Read the repository identity, available root, headroom, warnings, and any existing lane identity.
2. Save returned `scope.repo` and `scope.root`; pass them on each later tool call and worker handoff.
3. Call `paragit_discover`. Inspect project IDs/paths, profiles, dependency warnings, and pages. Request subsequent pages when `nextOffset` is nonzero.
4. Select the smallest set that includes the code, tests, generated inputs, root build configuration, and declared project dependencies. Do not select all source to hide missing inputs. Ask the user when a dependency or scope is ambiguous.

## Preview and create

1. Use `paragit_create` with a unique lane `name`, explicit `projects` or an owner-defined `profile`, and `dryRun: true`. Pass `git: true` only when local diff/commit tracking inside the lane is requested, and pass `allowTempRoot: true` only when the user explicitly consents to a temporary root.
2. Review the full plan, selected paths, warnings, source bytes, storage headroom, and owner limits. A dry-run is not an apply token; ParaGit rechecks current state when applying.
3. If the user requested lane creation and the preview matches the request, repeat the same scope and selection with `dryRun: false`. Otherwise present the preview and wait for the user.
4. Verify the returned lane identity with `paragit_lane_context` and `paragit_status` before assigning work.
5. To include an omitted project later, preview `paragit_expand` first; apply only after the new selection is understood.

## Coordinate writers

Create one uniquely named lane per independently writing agent. ParaGit provides scoped source and ownership/reconciliation primitives, not an execution scheduler. Use the host's existing agent/subagent facility when available. Assign exact write and excluded paths, test commands, output directories, dependency policy, and a human review owner. Do not assign overlapping files without naming one writer as owner.

Workers must confirm the exact lane path through `paragit_status`. Host permissions and the host's own sandbox control filesystem access; ParaGit's selected projects are not a write allowlist. Keep build output, test state and runtime configuration inside the worker's lane. Reuse compatible package-manager caches under their documented concurrency rules. Avoid restoring into a dependency tree shared by other active lanes.

For existing-lane CLI commands inside the lane, omit the name or pass its matching name. Stop and check your working directory if ParaGit reports a conflicting lane name.

## Recover safely

On busy, stale, low-space, or incomplete-operation errors, reread status and coordinate. Do not delete locks/journals, alter `.paragit` metadata, or retry with broadened selection. Use `paragit_recover` only for a ParaGit-recorded interrupted operation, then reread status. Preserve the lane and report any block that remains.

Use the server's tool descriptions and `paragit://guide` for exact scope and pagination details. See [host orchestration](references/host-orchestration.md) for handoff fields.
