package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"paragit/internal/fsops"
	"paragit/internal/git"
	"paragit/internal/model"
	"paragit/internal/state"
)

func verifyDiscardKind(name string, mode os.FileMode, kind model.FileKind) error {
	if kind == model.Regular && mode.IsRegular() || kind == model.Symlink && mode&os.ModeSymlink != 0 {
		return nil
	}
	return model.Fail(3, "quarantine-changed", "File type changed; preserved in quarantine: "+name)
}

func (e *Engine) Destroy(ctx context.Context, name string, force, dryRun bool) (Report, error) {
	report := Report{Command: "destroy"}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	record, readErr := e.readRegistration(name)
	if readErr == nil && record.Phase == "ready" {
		if gone, goneErr := e.laneDirectoryGone(record); goneErr != nil {
			return report, goneErr
		} else if gone {
			return e.destroyMissing(ctx, record, dryRun)
		}
	} else if readErr == nil && record.Phase == "creating" {
		return e.destroyUnfinished(ctx, record, force, dryRun)
	} else if readErr == nil && record.Phase == "deleting" && force {
		return e.destroyForceDeleting(ctx, record, dryRun)
	}
	opened, err := e.openLane(ctx, name)
	if err != nil {
		if force && readErr == nil && record.Phase == "ready" {
			var failure *model.Failure
			if errors.As(err, &failure) && (failure.Code == "recovery-required" || failure.Code == "workspace-not-ready") {
				return e.destroyForceBroken(ctx, record, dryRun)
			}
		}
		return report, err
	}
	defer opened.close()
	var registry *fsops.Root
	var registryLock, laneLock *state.Lock
	if !dryRun {
		registry, registryLock, err = e.rootLock()
		if err != nil {
			return report, err
		}
		defer registry.Close()
		defer registryLock.Close()
		laneLock, err = e.reloadLocked(ctx, opened)
		if err != nil {
			return report, err
		}
		defer laneLock.Close()
	}
	if !force && len(opened.snapshot.Conflicts) > 0 {
		return report, model.Fail(3, "unresolved-work", "Resolve or explicitly discard conflicts before deletion")
	}
	if !force && opened.snapshot.Manifest.LocalGit {
		if err = e.verifyCleanLocalGit(ctx, opened); err != nil {
			return report, err
		}
	}
	record = opened.record
	record.Phase = "deleting"
	record.Force = force
	record.Quarantine = filepath.Join(e.WorkRoot, ".paragit-trash-"+record.ID)
	record.DeleteFiles = map[string]model.FileVersion{}
	record.DeleteDirs = []string{}
	discarded := []string{}
	copied := opened.contextFoldedSet()
	contextEdited := 0
	err = opened.root.Walk(func(relative string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if relative == "." {
			return nil
		}
		if entry.IsDir() {
			record.DeleteDirs = append(record.DeleteDirs, relative)
			return nil
		}
		metadata := strings.HasPrefix(relative, ".paragit/") || (opened.snapshot.Manifest.LocalGit && strings.HasPrefix(relative, ".git/"))
		mapping := false
		for _, m := range opened.snapshot.Manifest.Mappings {
			if relative == m.Path {
				mapping = true
			}
		}
		if force {
			kind := model.Regular
			if entry.Type()&os.ModeSymlink != 0 {
				kind = model.Symlink
			}
			record.DeleteFiles[relative] = model.FileVersion{Kind: kind}
			return nil
		}
		if metadata {
			kind := model.Regular
			if entry.Type()&os.ModeSymlink != 0 {
				kind = model.Symlink
			}
			record.DeleteFiles[relative] = model.FileVersion{Kind: kind}
			record.DeleteVolatile = append(record.DeleteVolatile, relative)
			return nil
		}
		before, known := opened.snapshot.Baseline.Files[relative]
		if recorded, isContext := copied[foldCasePath(relative)]; isContext && !metadata && !mapping && !known {
			// A private copy of agent instructions from the main checkout.
			version, _, readErr := state.ReadVersion(opened.root, relative, model.FileVersion{}, false)
			if readErr != nil {
				return readErr
			}
			if version.Exists() && version.Hash != recorded.Hash {
				contextEdited++
			}
			record.DeleteFiles[relative] = version
			return nil
		}
		if !metadata && !mapping && !known && opened.discardable(relative) {
			// Build output the owner declared disposable. Its content is not read: that
			// is what made a 80 MB build artifact stop destroy. Only its kind is
			// recorded, enough to refuse a surprise (a directory appearing where a
			// file was) while the lane sits in quarantine.
			kind := model.Regular
			if entry.Type()&os.ModeSymlink != 0 {
				kind = model.Symlink
			}
			record.DeleteFiles[relative] = model.FileVersion{Kind: kind}
			record.DeleteVolatile = append(record.DeleteVolatile, relative)
			discarded = append(discarded, relative)
			return nil
		}
		if !metadata && !mapping && !known {
			return model.Fail(3, "unexported-local-file", "Local-only file would be lost, including ignored files: "+relative+". Preserve it or explicitly use --force")
		}
		current, _, readErr := state.ReadVersion(opened.root, relative, before, opened.snapshot.Manifest.RespectExecutableBits)
		if readErr != nil {
			return readErr
		}
		if !metadata && !mapping && !before.Equal(current) {
			return model.Fail(3, "unexported-changes", "Unpromoted local changes would be lost: "+relative)
		}
		if mapping {
			target, readErr := opened.root.Readlink(relative)
			if readErr != nil {
				return readErr
			}
			for _, m := range opened.snapshot.Manifest.Mappings {
				if relative == m.Path && target != m.Target {
					return model.Fail(3, "mapping-retargeted", "Dependency mapping changed; nothing was deleted")
				}
			}
		}
		record.DeleteFiles[relative] = current
		return nil
	})
	if err != nil {
		return report, err
	}
	if !force {
		for path, baseline := range opened.snapshot.Baseline.Files {
			if baseline.Exists() {
				if _, found := record.DeleteFiles[path]; !found {
					return report, model.Fail(3, "unexported-deletion", "Unpromoted local deletion would be lost: "+path)
				}
			}
		}
	}
	report.Plan = &Plan{Action: "destroy", Files: []string{name}, Effects: []string{"Verify registered ownership and local contributions", "Quarantine the lane before deleting owned entries without following links", "Retain separate review worktrees"}}
	if len(copied) > 0 {
		effect := fmt.Sprintf("Discard %d private agent-context copies (the originals in the main checkout are untouched)", len(copied))
		if contextEdited > 0 {
			effect += fmt.Sprintf("; %d were edited in the lane and those edits are lost", contextEdited)
		}
		report.Plan.Effects = append(report.Plan.Effects, effect)
	}
	if len(discarded) > 0 {
		report.Plan.Effects = append(report.Plan.Effects, fmt.Sprintf("Discard %d local-only files matching the owner's destroy.discard patterns (for example %s)", len(discarded), discarded[0]))
	}
	if !opened.snapshot.Manifest.OwnerConfig && opened.snapshot.Manifest.Config.Destroy != nil {
		report.Warnings = append(report.Warnings, "destroy.discard in a repository-committed configuration is ignored; only an owner-supplied --config can grant it.")
	}
	if dryRun {
		report.Message = "Deletion planned; no registry or filesystem changes were made."
		return report, nil
	}
	if err = saveRegistration(registry, record); err != nil {
		return report, err
	}
	laneLock.Close()
	opened.close()
	if err = leaveDestroyingLane(record.Path, e.WorkRoot); err != nil {
		return report, fmt.Errorf("cannot leave lane before deletion: %w", err)
	}
	if err = e.finishDeletion(ctx, registry, record); err != nil {
		return report, fmt.Errorf("deletion stopped with recoverable registry state: %w", err)
	}
	report.Message = "Owned lane removed. Shared targets and separate review worktrees were not deleted."
	return report, nil
}

// destroyUnfinished discards a lane whose creation never completed. Recover
// retries the creation, which cannot help when the cause is permanent (a name the
// volume cannot hold, a path it refuses), and every other command refuses a lane
// that is not ready, so without this the registration, its pinned ref and the
// partial directory could only be removed by editing ParaGit's registry by hand.
//
// Nothing in such a lane was ever handed to an agent or a person: creation did
// not return success. Even so, deleting a directory is destructive, so it needs
// the same explicit --force as discarding a lane's own changes, and it reuses the
// quarantine-then-verified-removal path of an ordinary deletion. Review
// worktrees cannot exist yet.
func (e *Engine) destroyUnfinished(ctx context.Context, record registration, force, dryRun bool) (Report, error) {
	report := Report{Command: "destroy"}
	if !force {
		return report, model.Fail(3, "recovery-required", "Lane creation did not finish. Run recover to retry it; if recover fails the same way, discard the unfinished lane with destroy "+record.Name+" --force")
	}
	if record.Path != filepath.Join(e.WorkRoot, record.Name) || record.CommonGitDir != e.Repository.CommonDir {
		return report, model.Fail(3, "ownership-mismatch", "The unfinished lane is not registered to this repository and lane root; nothing was deleted")
	}
	report.Plan = &Plan{Action: "destroy", Files: []string{record.Name}, Effects: []string{"Discard the partly created lane directory", "Remove its registration and pinned ref", "No review worktree exists for a lane that never finished creating"}}
	if dryRun {
		report.Message = "Discarding the unfinished lane planned; no registry or filesystem changes were made."
		return report, nil
	}
	registry, registryLock, err := e.rootLock()
	if err != nil {
		return report, err
	}
	defer registry.Close()
	defer registryLock.Close()
	// The phase can only move forward under the lock, so decide on a fresh read.
	record, err = e.readRegistration(record.Name)
	if err != nil {
		return report, err
	}
	if record.Phase != "creating" {
		return report, model.Fail(3, "recovery-required", "The lane changed state while it was being discarded; read its status and try again")
	}
	record.Phase = "deleting"
	record.Force = true
	record.Seed = nil
	record.Quarantine = filepath.Join(e.WorkRoot, ".paragit-trash-"+record.ID)
	record.DeleteFiles = map[string]model.FileVersion{}
	record.DeleteDirs = []string{}
	if info, statErr := os.Lstat(record.Path); statErr == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return report, model.Fail(3, "ownership-mismatch", "The lane path is not a directory ParaGit created; nothing was deleted")
		}
		root, openErr := e.openFileRoot(record.Path)
		if openErr != nil {
			return report, openErr
		}
		walkErr := root.Walk(func(relative string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if relative == "." {
				return nil
			}
			if entry.IsDir() {
				record.DeleteDirs = append(record.DeleteDirs, relative)
				return nil
			}
			kind := model.Regular
			if entry.Type()&os.ModeSymlink != 0 {
				kind = model.Symlink
			}
			record.DeleteFiles[relative] = model.FileVersion{Kind: kind}
			return nil
		})
		root.Close()
		if walkErr != nil {
			return report, walkErr
		}
	} else if !os.IsNotExist(statErr) {
		return report, statErr
	}
	if err = saveRegistration(registry, record); err != nil {
		return report, err
	}
	if err = leaveDestroyingLane(record.Path, e.WorkRoot); err != nil {
		return report, fmt.Errorf("cannot leave lane before deletion: %w", err)
	}
	if err = e.finishDeletion(ctx, registry, record); err != nil {
		return report, fmt.Errorf("deletion stopped with recoverable registry state: %w", err)
	}
	report.Message = "Unfinished lane discarded: its partial directory, registration and pinned ref are gone."
	return report, nil
}

func collectEntriesForForceDelete(root *fsops.Root) (map[string]model.FileVersion, []string, error) {
	files := map[string]model.FileVersion{}
	dirs := []string{}
	err := root.Walk(func(relative string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if relative == "." {
			return nil
		}
		if entry.IsDir() {
			dirs = append(dirs, relative)
			return nil
		}
		kind := model.Regular
		if entry.Type()&os.ModeSymlink != 0 || !entry.Type().IsRegular() {
			kind = model.Symlink
		}
		files[relative] = model.FileVersion{Kind: kind}
		return nil
	})
	return files, dirs, err
}

func (e *Engine) destroyForceBroken(ctx context.Context, record registration, dryRun bool) (Report, error) {
	report := Report{Command: "destroy", Plan: &Plan{Action: "destroy", Files: []string{record.Name}, Effects: []string{"Verify ownership and force-discard an unrecoverable lane without following shared links", "Retain separate review worktrees and shared targets"}}}
	if dryRun {
		report.Message = "Force-discard of unrecoverable lane planned; nothing was changed."
		return report, nil
	}
	registry, registryLock, err := e.rootLock()
	if err != nil {
		return report, err
	}
	defer registry.Close()
	defer registryLock.Close()
	record, err = e.readRegistration(record.Name)
	if err != nil {
		return report, err
	}
	if record.Phase != "ready" {
		return report, model.Fail(3, "recovery-required", "The lane changed state while it was being discarded; read its status and try again")
	}
	info, err := os.Lstat(record.Path)
	if err != nil {
		return report, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return report, model.Fail(3, "ownership-mismatch", "The lane path is not a directory ParaGit created; nothing was deleted")
	}
	root, err := e.openFileRoot(record.Path)
	if err != nil {
		return report, err
	}
	var laneLock *state.Lock
	if _, metaErr := root.Lstat(".paragit"); metaErr == nil {
		laneLock, err = state.Acquire(root, ".paragit/lock")
		if err != nil {
			root.Close()
			return report, err
		}
		store := state.New(root)
		snap, loadErr := store.Load()
		if loadErr != nil {
			laneLock.Close()
			root.Close()
			return report, loadErr
		}
		if snap.Manifest.ID != record.ID || snap.Manifest.Name != record.Name || snap.Manifest.CommonGitDir != e.Repository.CommonDir {
			laneLock.Close()
			root.Close()
			return report, model.Fail(3, "ownership-mismatch", "Registry and lane metadata disagree")
		}
	}
	files, dirs, walkErr := collectEntriesForForceDelete(root)
	if laneLock != nil {
		laneLock.Close()
	}
	root.Close()
	if walkErr != nil {
		return report, walkErr
	}
	record.Phase = "deleting"
	record.Force = true
	record.Quarantine = filepath.Join(e.WorkRoot, ".paragit-trash-"+record.ID)
	record.DeleteFiles = files
	record.DeleteDirs = dirs
	if err = saveRegistration(registry, record); err != nil {
		return report, err
	}
	if err = leaveDestroyingLane(record.Path, e.WorkRoot); err != nil {
		return report, fmt.Errorf("cannot leave lane before deletion: %w", err)
	}
	if err = e.finishDeletion(ctx, registry, record); err != nil {
		return report, fmt.Errorf("deletion stopped with recoverable registry state: %w", err)
	}
	report.Message = "Unrecoverable lane force-discarded: its directory, registration and pinned ref are gone."
	return report, nil
}

func (e *Engine) destroyForceDeleting(ctx context.Context, record registration, dryRun bool) (Report, error) {
	report := Report{Command: "destroy", Plan: &Plan{Action: "destroy", Files: []string{record.Name}, Effects: []string{"Force-complete quarantined deletion without following shared links", "Retain separate review worktrees and shared targets"}}}
	if dryRun {
		report.Message = "Force-cleanup of quarantined lane planned; nothing was changed."
		return report, nil
	}
	registry, registryLock, err := e.rootLock()
	if err != nil {
		return report, err
	}
	defer registry.Close()
	defer registryLock.Close()
	record, err = e.readRegistration(record.Name)
	if err != nil {
		return report, err
	}
	if record.Phase != "deleting" {
		return report, model.Fail(3, "recovery-required", "The lane changed state while it was being discarded; read its status and try again")
	}
	expected := filepath.Join(e.WorkRoot, ".paragit-trash-"+record.ID)
	if info, statErr := os.Lstat(expected); statErr == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return report, model.Fail(3, "ownership-mismatch", "Quarantine path is not a directory ParaGit created; nothing was deleted")
		}
		root, openErr := e.openFileRoot(expected)
		if openErr != nil {
			return report, openErr
		}
		files, dirs, walkErr := collectEntriesForForceDelete(root)
		root.Close()
		if walkErr != nil {
			return report, walkErr
		}
		record.DeleteFiles = files
		record.DeleteDirs = dirs
		record.DeleteVolatile = nil
	} else if !os.IsNotExist(statErr) {
		return report, statErr
	}
	record.Force = true
	record.Quarantine = expected
	if err = saveRegistration(registry, record); err != nil {
		return report, err
	}
	if err = e.finishDeletion(ctx, registry, record); err != nil {
		return report, fmt.Errorf("deletion stopped with recoverable registry state: %w", err)
	}
	report.Message = "Quarantined lane force-discarded: its directory, registration and pinned ref are gone."
	return report, nil
}

func (e *Engine) finishDeletion(ctx context.Context, registry *fsops.Root, record registration) error {
	expected := filepath.Join(e.WorkRoot, ".paragit-trash-"+record.ID)
	if record.Quarantine != expected {
		return fmt.Errorf("invalid quarantine identity")
	}
	_, quarantineErr := os.Lstat(expected)
	_, originalErr := os.Lstat(record.Path)
	if os.IsNotExist(quarantineErr) && originalErr == nil {
		if err := registry.Rename(record.Name, filepath.Base(expected)); err != nil {
			return err
		}
	} else if quarantineErr == nil && originalErr == nil {
		return model.Fail(3, "deletion-path-collision", "Both original and quarantine paths exist; neither was deleted")
	} else if os.IsNotExist(quarantineErr) && os.IsNotExist(originalErr) {
		if err := e.Repository.Unpin(ctx, record.ID); err != nil {
			return err
		}
		return registry.Remove(registrationPath(record.Name))
	} else if quarantineErr != nil && !os.IsNotExist(quarantineErr) {
		return quarantineErr
	}
	root, err := e.openFileRoot(expected)
	if err != nil {
		return err
	}
	dirs := map[string]bool{}
	for _, name := range record.DeleteDirs {
		dirs[name] = true
	}
	volatile := make(map[string]bool, len(record.DeleteVolatile))
	for _, name := range record.DeleteVolatile {
		volatile[name] = true
	}
	// Reject files created after quarantine. A failed deletion must not quietly
	// widen the original discard authorization on a later recovery attempt.
	err = root.Walk(func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name == "." {
			return nil
		}
		if entry.IsDir() {
			if !dirs[name] {
				return model.Fail(3, "quarantine-changed", "New directory in quarantine: "+name)
			}
			return nil
		}
		before, ok := record.DeleteFiles[name]
		if !ok {
			return model.Fail(3, "quarantine-changed", "New file in quarantine: "+name)
		}
		if volatile[name] {
			return verifyDiscardKind(name, entry.Type(), before.Kind)
		}
		if !record.Force {
			current, _, readErr := state.ReadVersion(root, name, before, false)
			if readErr != nil {
				return readErr
			}
			if !current.Equal(before) {
				return model.Fail(3, "quarantine-changed", "Edited file in quarantine: "+name)
			}
		}
		return nil
	})
	if err != nil {
		root.Close()
		return err
	}
	names := []string{}
	for name := range record.DeleteFiles {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := strings.HasPrefix(names[i], ".paragit/"), strings.HasPrefix(names[j], ".paragit/")
		if a != b {
			return !a
		}
		return names[i] < names[j]
	})
	for _, name := range names {
		if err = ctx.Err(); err != nil {
			root.Close()
			return err
		}
		info, statErr := root.Lstat(name)
		if os.IsNotExist(statErr) {
			continue
		} else if statErr != nil {
			root.Close()
			return statErr
		}
		if volatile[name] {
			if err = verifyDiscardKind(name, info.Mode(), record.DeleteFiles[name].Kind); err != nil {
				root.Close()
				return err
			}
		} else if !record.Force {
			current, _, readErr := state.ReadVersion(root, name, record.DeleteFiles[name], false)
			if readErr != nil {
				root.Close()
				return readErr
			}
			if !current.Equal(record.DeleteFiles[name]) {
				root.Close()
				return model.Fail(3, "quarantine-changed", "Edited file preserved in quarantine: "+name)
			}
		}
		allowChmod := record.Force || volatile[name] || strings.HasPrefix(name, ".git/") || strings.HasPrefix(name, ".paragit/")
		if err = removeWithReadOnlyClear(root, name, false, allowChmod); err != nil {
			root.Close()
			return err
		}
	}
	sort.Slice(record.DeleteDirs, func(i, j int) bool {
		a, b := strings.Count(record.DeleteDirs[i], "/"), strings.Count(record.DeleteDirs[j], "/")
		if a != b {
			return a > b
		}
		return record.DeleteDirs[i] > record.DeleteDirs[j]
	})
	for _, name := range record.DeleteDirs {
		if err = removeWithReadOnlyClear(root, name, true, record.Force || strings.HasPrefix(name, ".git") || strings.HasPrefix(name, ".paragit")); err != nil && !os.IsNotExist(err) {
			root.Close()
			return err
		}
	}
	root.Close()
	if err = registry.Remove(filepath.Base(expected)); err != nil {
		return err
	}
	if err = e.Repository.Unpin(ctx, record.ID); err != nil {
		return err
	}
	return registry.Remove(registrationPath(record.Name))
}

func removeWithReadOnlyClear(root *fsops.Root, name string, isDir, allowChmod bool) error {
	err := root.Remove(name)
	if err == nil || os.IsNotExist(err) || !allowChmod {
		return err
	}
	info, statErr := root.Lstat(name)
	if statErr != nil || info.Mode()&os.ModeSymlink != 0 {
		return err
	}
	if isDir && info.IsDir() {
		_ = os.Chmod(filepath.Join(root.Path, filepath.FromSlash(name)), 0700)
		return root.Remove(name)
	}
	if !isDir && info.Mode().IsRegular() {
		_ = os.Chmod(filepath.Join(root.Path, filepath.FromSlash(name)), 0600)
		return root.Remove(name)
	}
	return err
}

func (e *Engine) verifyCleanLocalGit(ctx context.Context, opened *lane) error {
	info, err := opened.root.Lstat(".git")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return model.Fail(3, "ownership-mismatch", "Lane .git is not a standalone directory; inspect before destroying")
	}
	laneDir := opened.root.Path
	out, err := e.Repository.Run(ctx, laneDir, nil, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return model.Fail(3, "unexported-local-commits", "Local Git repository in lane has an unreadable HEAD; inspect or pass --force")
	}
	headOID := strings.TrimSpace(string(out))
	if !git.ValidObjectID(headOID) {
		return model.Fail(3, "unexported-local-commits", "Local Git repository in lane has an invalid HEAD; inspect or pass --force")
	}
	if expected := opened.snapshot.Manifest.LocalGitBaseline; expected != "" && headOID != expected {
		return model.Fail(3, "unexported-local-commits", "Local Git repository in lane contains commits beyond its baseline; export them or explicitly use --force")
	}
	refsOut, err := e.Repository.Run(ctx, laneDir, nil, "for-each-ref", "--format=%(refname) %(objectname)")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(strings.TrimSpace(string(refsOut)), "\n") {
		if line == "" {
			continue
		}
		if line != "refs/heads/main "+headOID {
			return model.Fail(3, "unexported-local-commits", "Local Git repository in lane contains extra branches, tags, remotes or stashes; export them or explicitly use --force")
		}
	}
	if opened.snapshot.Manifest.LocalGitBaseline == "" {
		countOut, countErr := e.Repository.Run(ctx, laneDir, nil, "rev-list", "--count", "HEAD")
		if countErr != nil || strings.TrimSpace(string(countOut)) != "1" {
			return model.Fail(3, "unexported-local-commits", "Local Git repository in lane contains commits beyond its baseline; export them or explicitly use --force")
		}
	}
	if _, diffErr := e.Repository.Run(ctx, laneDir, nil, "diff-index", "--cached", "--quiet", "HEAD", "--"); diffErr != nil {
		return model.Fail(3, "unexported-local-commits", "Local Git repository in lane has staged index changes; inspect or explicitly use --force")
	}
	return nil
}
