package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"paragit/internal/eol"
	"paragit/internal/model"
	"paragit/internal/state"
)

func (e *Engine) mergeText(ctx context.Context, base, local, upstream []byte) ([]byte, bool, error) {
	if bytes.ContainsRune(base, 0) || bytes.ContainsRune(local, 0) || bytes.ContainsRune(upstream, 0) {
		return nil, false, nil
	}
	directory, err := os.MkdirTemp("", "paragit-merge-")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(directory)
	for name, body := range map[string][]byte{"base": base, "local": local, "upstream": upstream} {
		if err = os.WriteFile(filepath.Join(directory, name), body, 0600); err != nil {
			return nil, false, err
		}
	}
	command := e.Repository.Command(ctx, directory, "merge-file", "--stdout", "--diff3", "-L", "local", "-L", "base", "-L", "upstream", "--", "local", "base", "upstream")
	var output, diagnostics bytes.Buffer
	command.Stdout = &output
	command.Stderr = &diagnostics
	if err = command.Run(); err != nil {
		var exit *exec.ExitError
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if ok := errors.As(err, &exit); ok && exit.ExitCode() > 0 && exit.ExitCode() <= 127 {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("git merge-file: %w: %s", err, diagnostics.String())
	}
	if int64(output.Len()) > model.InlineFileBytes() {
		return nil, false, fmt.Errorf("merged file exceeds the %d MiB in-memory limit", model.InlineFileBytes()>>20)
	}
	return output.Bytes(), true, nil
}
func (e *Engine) Sync(ctx context.Context, name string, dryRun bool) (Report, error) {
	report := Report{Command: "sync"}
	opened, err := e.openLane(ctx, name)
	if err != nil {
		return report, err
	}
	defer opened.close()
	if !dryRun {
		lock, lockErr := e.lockLaneMutation(ctx, opened)
		if lockErr != nil {
			return report, lockErr
		}
		defer lock.Close()
	}
	report.Workspace = view(opened.snapshot)
	report.Generation = opened.snapshot.Manifest.Generation
	if len(opened.snapshot.Conflicts) > 0 {
		report.ExitCode = 1
		report.Conflicts = opened.snapshot.Conflicts
		report.Message = "Resolve the recorded conflicts before syncing a newer snapshot."
		return report, nil
	}
	_, commit, err := e.Repository.Resolve(ctx, opened.snapshot.Manifest.Branch)
	if err != nil {
		return report, err
	}
	if commit == opened.snapshot.Manifest.SyncedCommit {
		report.ExitCode = 4
		report.Message = "The selected upstream snapshot has not changed."
		if !dryRun && e.contextPolicy().RefreshOnSync {
			beforeGen := opened.snapshot.Manifest.Generation
			e.syncContext(ctx, opened, &report)
			if opened.snapshot.Manifest.Generation != beforeGen {
				report.ExitCode = 0
				report.Generation = opened.snapshot.Manifest.Generation
				report.Workspace = view(opened.snapshot)
			}
		}
		return report, nil
	}
	tree, err := e.selectedTree(ctx, commit, opened.snapshot.Manifest.Selection)
	if err != nil {
		return report, err
	}
	names, err := e.validateTree(tree, opened.snapshot.Manifest.Selection, false)
	if err != nil {
		return report, err
	}
	plan, err := e.checkoutPlan(ctx, commit, names)
	if err != nil {
		return report, err
	}
	current, err := e.scan(ctx, opened)
	if err != nil {
		return report, err
	}
	keys := map[string]bool{}
	for name := range opened.snapshot.Baseline.Files {
		keys[name] = true
	}
	for name := range current {
		keys[name] = true
	}
	for _, name := range names {
		keys[name] = true
	}
	names = names[:0]
	for filename := range keys {
		for _, mapping := range opened.snapshot.Manifest.Mappings {
			if filename == mapping.Path || strings.HasPrefix(filename, mapping.Path+"/") {
				return report, model.Fail(3, "mapping-overlaps-source", "Upstream source overlaps a shared dependency mapping; unshare it before syncing")
			}
		}
		names = append(names, filename)
	}
	sort.Strings(names)
	report.Plan = &Plan{Action: "sync", Files: names, FileCount: len(names), Effects: []string{"Reconcile the pinned upstream snapshot against each accepted baseline", "Preserve local contributions and record unresolved conflicts"}}
	if dryRun {
		report.Message = "Sync candidates inspected without writes. Text-merge outcomes are evaluated during apply."
		return report, nil
	}
	reader, err := e.Repository.Reader(ctx)
	if err != nil {
		return report, err
	}
	defer reader.Close()
	next := newGeneration(opened.snapshot)
	type edit struct {
		name          string
		before, after model.FileVersion
	}
	edits := []edit{}
	for _, filename := range names {
		if err = ctx.Err(); err != nil {
			return report, err
		}
		base := opened.snapshot.Baseline.Files[filename]
		var readErr error
		up := model.FileVersion{Kind: model.Missing}
		var upBody []byte
		if entry, ok := tree[filename]; ok {
			rule := plan.rule(filename)
			sameBlob := base.ObjectID == entry.ObjectID && base.Exists()
			if sameBlob && base.Kind == model.Symlink && entry.Mode == 0120000 {
				up = base
			} else if sameBlob && base.Kind == model.Regular && (entry.Mode == 0100644 || entry.Mode == 0100755) && (base.Large() || base.Eol == rule) {
				up = base
				up.Mode = entry.Mode & 0777
			} else {
				up, upBody, readErr = entryVersionFrom(reader, entry, rule)
				if readErr != nil {
					return report, readErr
				}
			}
		}
		if up.Equal(base) && up.Eol == base.Eol {
			// Upstream did not change this path, so the lane file is irrelevant
			// here and is not read. This keeps sync proportional to the change.
			continue
		}
		local, localBody, readErr := state.ReadVersion(opened.root, filename, opened.baselineFor(filename), opened.snapshot.Manifest.RespectExecutableBits)
		if readErr != nil {
			return report, readErr
		}
		desired, body := local, localBody
		conflict := false
		reason := "both sides changed"
		switch {
		case local.Equal(base):
			desired = up
			body = upBody
		case local.Kind == model.Regular && up.Kind == model.Regular && (local.Eol == eol.Raw) != (up.Eol == eol.Raw):
			conflict = true
			reason = "local changes overlap a change in upstream line-ending normalization"
		case up.Equal(base):
			// Both versions normalize text in the same way. Keep the local bytes
			// and adopt the new checkout token for subsequent writes.
		case local.Equal(up):
			// The existing file already describes the accepted upstream version.
		case base.Kind == model.Regular && local.Kind == model.Regular && up.Kind == model.Regular && base.ObjectID == up.ObjectID && base.Eol == up.Eol && !local.Large():
			// An upstream mode change is independent of an inline local edit,
			// including edits to binary files that cannot be text-merged.
			if local.Mode == base.Mode {
				desired.Mode = up.Mode
			}
		case base.Large() || local.Large() || up.Large():
			// A file too large to hold is never text-merged. If only one side
			// changed it was handled above; two different edits are a conflict
			// the owner settles by choosing a side.
			conflict = true
			reason = "both sides changed a file too large to merge as text"
		case base.Kind == model.Regular && local.Kind == model.Regular && up.Kind == model.Regular:
			baseBody, baseErr := reader.Read(base.ObjectID)
			if baseErr != nil {
				return report, baseErr
			}
			if upBody == nil {
				upBody, err = reader.Read(up.ObjectID)
				if err != nil {
					return report, err
				}
			}
			merged, clean, mergeErr := e.mergeText(ctx, baseBody, localBody, upBody)
			if mergeErr != nil {
				return report, mergeErr
			}
			if !clean {
				conflict = true
				reason = "overlapping text edits or binary content"
			} else {
				mode := local.Mode
				if local.Mode == base.Mode {
					mode = up.Mode
				}
				desired = model.Version(model.Regular, mode, merged)
				desired.Eol = up.Eol
				body = merged
			}
		default:
			conflict = true
			reason = "add/delete or file-type conflict"
		}
		if conflict {
			token, idErr := model.ID()
			if idErr != nil {
				return report, idErr
			}
			if local.Exists() && !local.Large() {
				if _, err = opened.store.PutBlob(localBody); err != nil {
					return report, err
				}
			}
			next.Conflicts = append(next.Conflicts, model.Conflict{ID: token, Path: filename, Reason: reason, Base: base, Local: local, Upstream: up, UpstreamCommit: commit})
			continue
		}
		next.Baseline.Files[filename] = up
		if !local.Equal(desired) || local.Equal(base) && local.Eol != desired.Eol {
			if desired.Exists() && desired.ObjectID == "" {
				// Merged and resolved content exists only here; Git-sourced
				// content is read from Git when the transaction is applied.
				if _, err = opened.store.PutBlob(body); err != nil {
					return report, err
				}
			}
			edits = append(edits, edit{filename, local, desired})
		}
	}
	if len(next.Conflicts) > 0 {
		next.Manifest.PendingCommit = commit
	} else {
		next.Manifest.SyncedCommit = commit
		next.Manifest.PendingCommit = ""
	}
	if err = e.Repository.Pin(ctx, next.Manifest.ID, commit); err != nil {
		return report, err
	}
	tx, err := opened.store.Begin(next)
	if err != nil {
		return report, err
	}
	for _, edit := range edits {
		if err = tx.AddStaged(edit.name, edit.before, edit.after, false); err != nil {
			return report, err
		}
	}
	if err = tx.Prepare(ctx); err != nil {
		return report, err
	}
	if err = tx.Apply(ctx); err != nil {
		return report, err
	}
	opened.snapshot = next
	current, err = e.scan(ctx, opened)
	if err != nil {
		return report, err
	}
	report.Workspace = view(next)
	report.Generation = next.Manifest.Generation
	report.Changes = changes(next.Baseline.Files, current)
	report.Conflicts = next.Conflicts
	report.Message = "Upstream reconciled. Local contributions remain pending until reviewed and integrated."
	if len(next.Conflicts) > 0 {
		report.ExitCode = 1
		report.Message = "Conflicts were recorded. Nonconflicting updates were applied; resolve each conflict explicitly."
	}
	if e.contextPolicy().RefreshOnSync {
		e.syncContext(ctx, opened, &report)
	}
	return report, nil
}

// syncContext keeps a lane's agent instructions current with the main checkout
// whenever the lane syncs. A failure is a warning: the source sync succeeded.
func (e *Engine) syncContext(ctx context.Context, opened *lane, report *Report) {
	result, err := e.refreshAgentContext(ctx, opened, false, nil)
	if err != nil {
		report.Warnings = append(report.Warnings, "agent context was not refreshed: "+err.Error())
		return
	}
	report.AgentContext = result
	report.Generation = opened.snapshot.Manifest.Generation
	report.Workspace = view(opened.snapshot)
	if len(result.Added)+len(result.Updated)+len(result.Removed) > 0 {
		report.Message += " " + contextOutcome(result, "Agent context refreshed")
	}
}
