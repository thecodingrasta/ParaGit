# Architecture

## Boundaries

`cmd/paragit` is the process entry point. `internal/cli` validates arguments and formats results. `internal/workspace` coordinates lifecycle, selection, reconciliation and review. `internal/git` owns structured Git process calls, snapshot reads and isolated indexes. `internal/fsops` owns path policy and native filesystem operations. `internal/state` owns snapshots, writer locks, content objects and recovery. `internal/project` reads declarative project boundaries.

The CLI is not the application model. `internal/mcpserver` adapts the same engine operations to the official Go MCP SDK over local stdio. Each call selects its repository/root without changing shared defaults. A repository-free server namespaces its default storage parent by repository identity; explicit roots use the existing engine ownership rules. Typed tools expose bounded collections, lane/build context, conflict content and human review preparation. Prompts and resources establish the controller/worker contract. Storage admission complements locks and ownership guards. Explicitly approved batch landing uses the local CLI.

## Stored state

Each lane stores one versioned snapshot at `.paragit/manifest.json`. It contains identity, source repository, resolved selection, accepted baseline versions, conflicts, mappings and review receipts. A separate registration under the workspace root ties the lane name and absolute path to the same repository and identity.

Baseline versions describe file kind, executable mode, content hash, size and Git object ID. Non-Git content up to 64 MiB is staged in a content-object store. Larger files (up to `PARAGIT_MAX_FILE_MIB`, default 2 GiB) are never staged or held in memory: they are streamed from Git into the lane and hashed on the way, compared by hash afterwards, never converted for line endings, and never text-merged (both sides changing one is a conflict). Expansion and synchronization retain file versions rather than all payloads in memory. Successful transactions collect unreferenced objects; interrupted planning can retain staging until the next successful mutation. There is no global storage quota. Accepted source commits are pinned under `refs/paragit/` so ordinary Git garbage collection does not discard a required baseline.

A mutation records its expected generation and before/after file versions in a journal. Apply validates preconditions, replaces individual files independently and writes one new state snapshot. Recovery verifies materialised bytes and protects edits made after the snapshot was committed. It uses the canonical version separately for Git and reconciliation. Current journals and review receipts stage writes inside reserved ParaGit metadata. Older temporary-looking files elsewhere need manual inspection.

Creation, review and deletion have registry/receipt phases for operations spanning more than one journal. File/directory transitions delete separately authorized files and then empty directories. Unplanned or newly written files block replacement. The root coordination record binds its mutation protocol to the native operating-system runtime. Ordinary registry and lane locks still coordinate writers. Historical executables can ignore the coordination record, so follow the [upgrade procedure](install.md#upgrade) before mixing generations of state.

Status inventories candidate paths once per call and uses that inventory for source selection and dependency warnings. It still reads content and checks dependency mappings. Version-only scans stream raw files larger than 1 MiB. Text files retain checkout normalization, and receipt approval revalidates content from disk.

This is recoverability, not a claim that a multi-file operation is one atomic filesystem transaction. ParaGit serialises its own writers. Editors must not concurrently modify the same files during apply.

## Reconciliation

Let B be the accepted upstream version, L the local lane version and U the new upstream version. Resolution chooses R, then stores U as the accepted baseline and R as local content. The difference U to R remains promotable. The baseline must never be replaced by R merely to make status clean.

Conflicts carry their own B/L/U provenance and identity. Resolving one path cannot clear another conflict or pretend the entire upstream snapshot is accepted. The global synchronized commit advances only when the selected content has been reconciled.

Sync checks Git file modes and checkout rules even when a blob ID stays the same. Clean files receive the new checkout representation. Edited text retains its working bytes when only the preferred newline format changes. Changes between raw and normalized comparison require explicit resolution when local content also changed.

## Review

A review records the selected changes and their provenance. The default is a worktree-free receipt. With `--worktree`, ParaGit materializes a separate full checkout with detached HEAD and initializes its baseline index without staging the lane's contributions. The original checkout's index is not used for lane scanning or review commits.

Preparing a worktree-free review takes the lane writer lock and checks root compatibility. Independent lanes can prepare these receipts concurrently. ParaGit revalidates the original lane identity and checks the fresh conflict state after reconciliation. Operations that use both the registry and a lane lock acquire the registry first. This includes explicit worktree preparation, deletion and coupled batch operations.

Explicit approval validates the saved receipt, lane generation and files. When a review has its own worktree, approval also validates its index and detached HEAD. A temporary index produces the reviewed tree. Worktree approval uses a compare-and-swap update of the detached review HEAD. The receipt distinguishes preparing, prepared, committing and committed states. Integration is a separate action.

Batch review combines ordered lane deltas against a target commit using an isolated Git index. Storage admission uses that commit and the captured lane deltas. ParaGit pins prepared batch candidates and approved worktree-free commits so Git can retain them. Approved single-review pins are removed when their lane is destroyed. Batch pins are retained with their receipts until pruned explicitly with `paragit batch-prune`. A batch receipt records each lane identity, generation and contribution digest, the exact candidate and the checkout that may land it. The local CLI prepares a Git ref transaction that locks HEAD and checks the expected branch and base. After recording landing intent, it uses Git's two-tree checkout and commits the ref transaction. Recovery completes recorded preparation or confirms the exact candidate reached the target. An uncertain checkout write requires inspection.

## Filesystem policy

Editable source uses independent file replacement, not hardlinks. Source symlinks must stay within the lane. Managed shared directories require explicit consent and have separate lifecycle checks. Deletion inventories owned entries, quarantines the lane and unlinks entries without descending through shared links.

Source builds require Go 1.27.4 or newer and use `os.Root`. There is no fallback backend for older toolchains. Windows uses native file locks and junction creation; Linux/macOS use advisory file locks and symlinks. Platform implementations share governance semantics, not identical operating-system APIs. See [SECURITY.md](../SECURITY.md) for the threat boundary.
