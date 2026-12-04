# Working with a lane

## Create and expand

Run from the original repository:

```sh
paragit create fix-parser --all
paragit status fix-parser
```

Edit the printed lane directory. By default it is ordinary editable source with no `.git`; pass `--git` on creation (`git: true` in MCP) if you want a standalone local `.git` with no remotes and no link to your main checkout. Creation reads the chosen commit even when the original checkout has staged, unstaged or untracked work. `--branch feature` selects that committed branch, not the current checkout's bytes.

`paragit expand fix-parser src/Extra` adds a project directory. Existing local edits remain in place. Root files and the lane's saved selection rules remain consistent across status, sync and review.

## Building and testing inside a lane

ParaGit never runs your build, tests or scripts. It gives each lane its own directory, so a build or test run there uses that lane's source, and its output (`bin`, `obj`, `node_modules`) stays in the lane. Two lanes, or two repositories, can build at the same time without touching each other or the main checkout.

The only thing a script needs is the lane's directory:

```sh
paragit path fix-parser                      # prints the directory and nothing else
cd "$(paragit path fix-parser)" && dotnet test
```

```powershell
Set-Location (paragit path fix-parser); dotnet test
```

`path` reads only the registry, so it is cheap to call at the top of every script. With a [repository settings file](settings.md#one-file-per-repository) it also needs no `--repo`, `--root` or `--config`. From inside a lane it needs no arguments at all. In JSON mode (`paragit path fix-parser --json`) the answer is `workspace.path`. Each lane also records its identity and source repository in `.paragit/manifest.json`; a script that has only a directory can ask `paragit status --workspace DIRECTORY`.

A repository's own scripts that resolve their location from a fixed checkout path (for example a test manager that hard-codes `$RepoRoot`, or an IIS configuration pointing at the main checkout) run against the main checkout wherever they are started. That is the script's path logic, not something ParaGit can change from outside: make such a script take the root from its own location (`$PSScriptRoot`; `git rev-parse` does not find the main checkout in a lane, which is Git-free by default or uses a standalone local `.git` under `--git`) or from an argument, and pass the lane directory. ParaGit copies your untracked agent and tool scripts into a lane only when you list them in `PARAGIT_AGENT_CONTEXT_INCLUDE`.

## Agent instructions

Each new lane receives a private copy of your untracked agent instruction files (rules, steering, prompts, skills) so an agent in the lane works with the project's guidance. They are not source: `status`, reviews and commits ignore them, and `destroy` discards them. `agent-context --refresh` (and `sync`) bring them up to date. See [agent context](agent-context.md).

## Line endings and file modes

A lane is written the way the repository's own checkout would be written, per path: `.gitattributes` (`text`, `eol`, `crlf`) at the pinned commit decides, then `core.autocrlf` and `core.eol` from your Git configuration. In a repository with `*.cs text eol=crlf`, `.cs` files are CRLF in the lane even when the Linux build creates it; in an LF repository they stay LF. The decision table is a port of Git's own and is tested byte for byte against `git checkout`.

ParaGit compares, hashes and merges the LF form Git stores. An editor that rewrites line endings therefore changes nothing, cannot turn an upstream edit into a conflict, and does not show as a modification. New files follow the same rules, so a CRLF file created by Visual Studio in an `eol=crlf` repository is committed as LF. A blob that already contains a carriage return is left exactly as committed, because converting it could not be reversed; Git itself reports such files as needing renormalisation.

Execute bits follow `core.fileMode`. A lane does not track them when the repository sets `core.fileMode=false`, on Windows, or when the lane's filesystem reports every file as executable (WSL's `/mnt/c` without metadata, FAT). ParaGit detects the last case itself, including for lanes created by v0.1.3.

## Sync

```sh
paragit sync fix-parser
```

ParaGit uses the locally available upstream ref. Fetch in the original repository yourself when you want newer remote commits. ParaGit never performs network Git operations.

For each selected path, reconciliation compares the accepted upstream baseline, local lane content and new upstream content. Independent text edits are merged. Binary, add/delete, file-type and overlapping text conflicts remain unresolved until chosen explicitly.

A conflict does not overwrite local bytes. `status --json` retains the conflict record and token across processes. Sync does not hide conflicts because another file was resolved or a global commit cursor advanced.

## Resolve

Read the conflict token from `status`. Choose exactly one of `--use-local`, `--use-upstream`, `--delete` or `--from-file`. The command syntax is:

```text
paragit resolve NAME PATH --expect-conflict TOKEN --use-local
paragit resolve NAME PATH --expect-conflict TOKEN --from-file RESOLVED-FILE
```

These uppercase terms are command arguments: `NAME` is the lane, `PATH` is repository-relative, `TOKEN` comes from status and `RESOLVED-FILE` is a file you reviewed. Do not invent tokens.

When the local file changed after the conflict was recorded, resolution also requires `--expect-local` with the SHA-256 of its current bytes. Review those bytes before acknowledging that hash.

After resolution, the upstream version becomes the accepted baseline. The chosen local result stays a contribution when it differs from upstream. Zero unresolved conflicts does not mean there is nothing to promote.

## Prepare a review

```sh
paragit merge fix-parser
paragit merge fix-parser --worktree   # optional: materialize a detached review folder on disk
```

This reconciles locally available upstream first. By default it prepares a **worktree-free** review receipt (recording the candidate diff and provenance without creating an extra checkout on disk). Pass `--worktree` when you want a full Git review worktree containing committed source and your contribution with a detached HEAD, an unchanged baseline index and unstaged edits. `--no-commit` is an explicit compatibility alias for preparing a review without committing.

When `--worktree` is used, review worktrees contain full tracked source, not only the active lane's selection, and ignored packages and caches are not copied or linked into the review. In both modes, the original checkout's HEAD, index and human edits are not changed.

Inspect the review with Git, including untracked additions. A prepared review is an exported copy, not proof of integration.

The original checkout does **not** need to be clean. You do not need to commit, stash or discard its staged, unstaged or untracked changes before preparing or inspecting a review. ParaGit reads the committed upstream snapshot and keeps the original checkout's HEAD, index and files untouched; those local checkout changes are not included in the lane review. Keep them safe and review them separately.

If `merge` finds an upstream conflict while syncing the lane, it stops before preparing a review and reports the conflict. ParaGit preserves the lane's local bytes and records the conflict; it does not choose a resolution for you. An agent can help resolve it when you explicitly assign that work and provide the needed product decisions, but review the resolution along with the resulting diff. Once conflicts are resolved, run `merge` again.

## Commit and integrate

After reviewing the exact prepared contents, request an explicit commit:

```text
paragit merge NAME --commit --approve --review RECEIPT --message MESSAGE
```

ParaGit checks the lane generation, review content, index and detached HEAD. It then commits through an isolated temporary index. It does not run Git hooks, sign the commit, attach a branch or push. Git must know an author and committer: set `user.name` and `user.email`, or export `GIT_AUTHOR_NAME`, `GIT_AUTHOR_EMAIL`, `GIT_COMMITTER_NAME` and `GIT_COMMITTER_EMAIL` for the ParaGit process. Without one the command stops with `git-identity-missing` before anything is written, and the same receipt can be approved again afterwards ([details](troubleshooting.md#merge-says-git-has-no-identity)).

A changed review is not silently overwritten or re-approved. Use normal Git to manage a deliberately edited review yourself, or preserve it and prepare a new lane contribution. ParaGit's approval path is for unchanged receipts.

Integrate the resulting commit using your normal review process. For example, a human may cherry-pick the commit onto the intended branch. ParaGit does not execute that integration. After the upstream ref contains the contribution, sync the lane again; it can then become clean.

## Review and land several lanes

Tell the agent which lanes to include, their order if it matters, and the target branch. Use the same `--repo` and `--root` as the selected lanes. The target must be a local branch. Prepare from its checkout so the same checkout can land the review.

```sh
paragit batch-review api-fix search-fix ui-fix --branch main --repo "REPO" --root "ROOT" --worktree --json
git -C REVIEW-PATH diff --no-ext-diff --no-textconv BASE CANDIDATE   # or in REPO when omitting --worktree
paragit batch-land BATCH-ID --repo "REPO" --root "ROOT" --approve
```

The first command prepares a candidate commit from the current local target commit (as a worktree-free receipt by default, or materialized on disk with `--worktree`). It combines only the listed lane contributions, in the given order. It uses each lane's accepted baseline, so the agent can prepare the batch after the branch has advanced. The printed `base`, `candidate` and `batch` ID (and `path` when `--worktree` is passed) identify the exact result. The diff includes new files. Run relevant checks on that result before showing it to the owner. Keep generated test outputs outside any materialized review or remove the outputs that validation created before landing.

If preparation reports a conflict, the agent can inspect the lane file and the base and combined blob IDs shown in `batchConflict`. Read committed or combined objects with `git cat-file blob OBJECT-ID`. Use the current token in a JSON file and pass it as `--from-file RESOLUTIONS` on the same batch review command. The choices are `lane`, `combined`, `delete` or `file`. For `file`, supply the resolved stored bytes as base64 in `content`. Include prior resolutions when another conflict is reported. Ask the owner if the intended behavior is unclear.

```json
{"resolutions":[{"token":"TOKEN-FROM-REPORT","choice":"combined"}]}
```

Approve the batch ID after inspecting the combined diff. An authorized agent can run `batch-land` from the checkout used to prepare it, with the target branch checked out. ParaGit validates the target, selected lanes, and review, then fast-forwards the branch to the candidate as one commit. Shut down concurrent Git mutations in that checkout during landing. A dirty checkout can be used throughout. Git blocks tracked, untracked or ignored file collisions that would overwrite local work. The owner can preserve or move the blocking edits and retry. A changed target or selected contribution requires a fresh combined review and approval.

If the repository requires signed merges through `merge.verifySignatures`, ParaGit blocks the unsigned candidate and keeps the review available. Use the repository's signing workflow for that review.

If review preparation returns a batch ID and is interrupted, run `paragit batch-recover BATCH-ID --repo "REPO" --root "ROOT"` with the same scope to complete its recorded review. Recovery can also record a completed landing when Git already advanced the exact branch to the candidate. If landing was interrupted and the branch did not advance, inspect the checkout's HEAD, index and files before retrying with a fresh batch. ParaGit never replays an uncertain checkout write automatically.

Keep any materialized combined review until integration or recovery is complete. Afterwards, remove its review folder with `git worktree remove REVIEW-PATH`, then clean up old batch receipts and candidate pins with `paragit batch-prune --all --repo "REPO" --root "ROOT"`. The selected lanes remain available. Sync a lane against the branch that now contains its contribution before checking whether it is ready for guarded cleanup.

## Delete

```sh
paragit destroy fix-parser --dry-run
paragit destroy fix-parser
```

Ordinary deletion refuses local changes, deleted source files, conflicts, unexported local commits/refs/staged changes in `--git` lanes (`unexported-local-commits`), and local-only files, including ignored files. An owner who wants build output to be disposable lists it under `destroy.discard` in an owner-supplied `--config` file (see [configuration](configuration.md)); only untracked files matching those patterns are then discarded without `--force`. A previously exported or committed review does not bypass this check. Only use `--force` after independently preserving anything valuable and explicitly deciding to discard the lane.

Deletion quarantines the owned lane, inventories its entries and removes links rather than their targets. Recovery does not broaden an earlier deletion decision to cover newly created files. Separate review worktrees remain available and must be managed through ordinary Git worktree commands when no longer needed.

### A lane whose directory was deleted

A lane whose creation did not finish shows the phase `creating`. `recover` retries it; if the cause is permanent (or a lane is stuck in an unrecoverable `ready` or `deleting` state), `destroy NAME --force` discards the lane (see [troubleshooting](troubleshooting.md#a-lane-is-stuck-in-the-creating-phase)).

If a lane directory is removed outside ParaGit, `list` shows it with phase `missing`, and `status`, `sync` and `recover` fail with `workspace-missing` naming the directory and the registration file. `paragit destroy NAME` clears it: it removes the registration and ParaGit's `refs/paragit` pins for that lane and nothing else. Review worktrees are kept and listed with the exact `git worktree remove` command for each. `--dry-run` shows the same without changing anything.

## Interrupted operations

```sh
paragit recover fix-parser --dry-run
paragit recover fix-parser
```

Recovery verifies recorded ownership and before/after states. It resumes a pending creation, transaction, review preparation, review commit or deletion. Later edits that do not match the recorded operation block replay. A process interrupted between two distinct journalled stages may need another `recover` invocation; a no-op returns exit code 4.

If a review was interrupted and its half-built worktree has since been edited, `recover` refuses to overwrite it and the lane stays blocked. `paragit recover NAME --abandon-review` (CLI only, not offered over MCP) drops that unfinished receipt so the lane works again. It deletes no files; remove the leftover review with the `git worktree remove` command it prints, then run `merge` for a fresh review. A review that reached `prepared` or beyond is never abandoned this way.

Do not remove journals or registry files to clear an error. Preserve the complete workspace root and consult [troubleshooting](troubleshooting.md).
