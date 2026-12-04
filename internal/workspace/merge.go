package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"paragit/internal/eol"
	"paragit/internal/fsops"
	"paragit/internal/git"
	"paragit/internal/model"
	"paragit/internal/project"
	"paragit/internal/state"
)

type MergeOptions struct {
	Commit, Approve, Worktree bool
	ReviewID, Message         string
}

func (e *Engine) Merge(ctx context.Context, name string, options MergeOptions, dryRun bool) (Report, error) {
	report := Report{Command: "merge"}
	if options.Commit {
		if options.Worktree {
			return report, model.Fail(2, "invalid-arguments", "--worktree applies to review preparation, not --commit")
		}
		if !options.Approve || options.ReviewID == "" || strings.TrimSpace(options.Message) == "" {
			return report, model.Fail(2, "commit-approval-required", "Commit requires --approve, --review RECEIPT and --message MESSAGE")
		}
		return e.commitReview(ctx, name, options, dryRun)
	}
	if options.Approve || options.ReviewID != "" || options.Message != "" {
		return report, model.Fail(2, "commit-mode-required", "Approval, receipt and message options require --commit")
	}
	if dryRun {
		status, err := e.Status(ctx, name)
		if err != nil {
			return report, err
		}
		report.Workspace = status.Workspace
		report.Conflicts = status.Conflicts
		report.ExitCode = status.ExitCode
		effects := []string{"Reconcile upstream before preparing a worktree-free review receipt", "Do not create a Git worktree, commit, or modify the source checkout"}
		if options.Worktree {
			effects = []string{"Reconcile upstream before preparing an unstaged separate review worktree", "Do not create a commit or modify the source checkout"}
		}
		report.Plan = &Plan{Action: "merge", Effects: effects}
		report.Message = "Review preparation planned. Text-merge outcomes are evaluated during apply."
		return report, nil
	}
	synced, err := e.Sync(ctx, name, false)
	if err != nil {
		return report, err
	}
	if len(synced.Conflicts) > 0 {
		synced.Command = "merge"
		return synced, nil
	}
	return e.prepareReview(ctx, name, synced.Workspace.ID, options.Worktree)
}

func (e *Engine) prepareReview(ctx context.Context, name, syncedID string, worktree bool) (Report, error) {
	report := Report{Command: "merge"}
	var registry *fsops.Root
	if worktree {
		var err error
		var registryLock *state.Lock
		registry, registryLock, err = e.rootLock()
		if err != nil {
			return report, err
		}
		defer registry.Close()
		defer registryLock.Close()
	} else if err := noGitAncestor(e.WorkRoot); err != nil {
		return report, err
	}
	opened, err := e.openLane(ctx, name)
	if err != nil {
		return report, err
	}
	defer opened.close()
	if opened.record.ID != syncedID {
		return report, model.Fail(3, "ownership-mismatch", "The lane changed after reconciliation; reselect the intended lane")
	}
	lock, err := e.lockLaneMutation(ctx, opened)
	if err != nil {
		return report, err
	}
	defer lock.Close()
	if len(opened.snapshot.Conflicts) > 0 {
		report.ExitCode = 1
		report.Workspace = view(opened.snapshot)
		report.Generation = opened.snapshot.Manifest.Generation
		report.Conflicts = opened.snapshot.Conflicts
		report.Message = "Resolve the recorded conflicts before preparing a review."
		return report, nil
	}
	_, commit, err := e.Repository.Resolve(ctx, opened.snapshot.Manifest.Branch)
	if err != nil {
		return report, err
	}
	if commit != opened.snapshot.Manifest.SyncedCommit {
		return report, model.Fail(3, "upstream-moved", "Upstream advanced after reconciliation; rerun merge")
	}
	current, err := e.scan(ctx, opened)
	if err != nil {
		return report, err
	}
	delta := changes(opened.snapshot.Baseline.Files, current)
	if len(delta) == 0 {
		report.ExitCode = 4
		report.Message = "No local source changes need review."
		return report, nil
	}
	for _, receipt := range opened.snapshot.Manifest.Reviews {
		if receipt.State == "prepared" && receipt.Generation == opened.snapshot.Manifest.Generation && receipt.Worktree == worktree {
			if err = e.verifyLaneReceipt(ctx, opened, receipt); err == nil {
				if receipt.Path != "" {
					if err = e.verifyReviewGit(ctx, receipt, receipt.BaseCommit); err != nil {
						return report, err
					}
					if err = e.verifyReviewFiles(ctx, receipt, opened.snapshot.Manifest.RespectExecutableBits); err != nil {
						return report, err
					}
					if _, indexErr := e.Repository.Run(ctx, receipt.Path, nil, "diff-index", "--cached", "--quiet", "--no-ext-diff", "--no-textconv", receipt.BaseCommit, "--"); indexErr != nil {
						continue
					}
				}
				report.Workspace = view(opened.snapshot)
				report.Generation = opened.snapshot.Manifest.Generation
				report.Review = &receipt
				report.Changes = delta
				report.Message = "Existing unchanged review reused."
				if warning := e.reviewLongPathWarning(ctx, receipt); warning != "" {
					report.Warnings = append(report.Warnings, warning)
				}
				return report, nil
			}
		}
	}
	reviewSelection := opened.snapshot.Manifest.Selection
	if worktree {
		reviewSelection = model.Selection{All: true}
	}
	tree, err := e.selectedTree(ctx, commit, reviewSelection)
	if err != nil {
		return report, err
	}
	names, err := e.validateTree(tree, reviewSelection, false)
	if err != nil {
		return report, err
	}
	plan, err := e.checkoutPlan(ctx, commit, names)
	if err != nil {
		return report, err
	}
	id, err := model.ID()
	if err != nil {
		return report, err
	}
	receipt := model.Review{ID: id, OwnedWrites: worktree, Worktree: worktree, State: "preparing", BaseCommit: commit, Files: map[string]model.FileVersion{}}
	if worktree {
		directoryName, dirErr := e.newReviewDirectory(name, id)
		if dirErr != nil {
			return report, dirErr
		}
		receipt.Path = filepath.Join(e.WorkRoot, ".paragit-reviews", directoryName)
	}
	reader, err := e.Repository.Reader(ctx)
	if err != nil {
		return report, err
	}
	defer reader.Close()
	for _, filename := range names {
		if err = ctx.Err(); err != nil {
			return report, err
		}
		version, body, versionErr := entryVersionFrom(reader, tree[filename], plan.rule(filename))
		if versionErr != nil {
			return report, versionErr
		}
		if version.Kind == model.Symlink {
			if err = validateLink(filename, string(body)); err != nil {
				return report, err
			}
		}
		receipt.Files[filename] = version
	}
	for _, change := range delta {
		version, body, readErr := state.ReadVersion(opened.root, change.Path, opened.baselineFor(change.Path), opened.snapshot.Manifest.RespectExecutableBits)
		if readErr != nil {
			return report, readErr
		}
		if !version.Equal(current[change.Path]) {
			return report, model.Fail(3, "file-changed", "Lane changed while preparing review")
		}
		if !version.Exists() {
			delete(receipt.Files, change.Path)
			continue
		}
		if version.Kind == model.Symlink {
			if err = validateLink(change.Path, string(body)); err != nil {
				return report, err
			}
		}
		if !version.Large() {
			if _, err = opened.store.PutBlob(body); err != nil {
				return report, err
			}
		}
		receipt.Files[change.Path] = version
	}
	if worktree {
		if err = noGitAncestor(filepath.Dir(receipt.Path)); err != nil {
			return report, err
		}
		if err = registry.MkdirAll(".paragit-reviews", 0700); err != nil {
			return report, err
		}
	} else {
		receipt.State = "prepared"
	}
	next := newGeneration(opened.snapshot)
	receipt.Generation = next.Manifest.Generation
	next.Manifest.Reviews = append(next.Manifest.Reviews, receipt)
	if err = saveSnapshot(opened.store, next); err != nil {
		return report, err
	}
	if worktree {
		if err = e.finishReview(ctx, opened.store, receipt); err != nil {
			return report, fmt.Errorf("review preparation preserved its receipt; run recover: %w", err)
		}
	}
	fresh, err := opened.store.Load()
	if err != nil {
		return report, err
	}
	for _, r := range fresh.Manifest.Reviews {
		if r.ID == receipt.ID {
			report.Review = &r
			break
		}
	}
	report.Workspace = view(fresh)
	report.Generation = fresh.Manifest.Generation
	report.Changes = delta
	if worktree {
		report.Message = "Unstaged review worktree prepared. Review its diff before an explicit commit. Main checkout was not changed."
	} else {
		report.Message = "Worktree-free review prepared (no review worktree created). Inspect reported changes or re-run with --worktree for an on-disk review worktree; approve with --commit --approve --review <id> --message <msg>."
	}
	if report.Review != nil && report.Review.Path != "" {
		if warning := e.reviewLongPathWarning(ctx, *report.Review); warning != "" {
			report.Warnings = append(report.Warnings, warning)
		}
	}
	return report, nil
}
func saveSnapshot(store *state.Store, next model.Snapshot) error {
	tx, err := store.Begin(next)
	if err != nil {
		return err
	}
	if err = tx.Prepare(context.Background()); err != nil {
		return err
	}
	return tx.Apply(context.Background())
}
func replaceReview(store *state.Store, receipt model.Review) (model.Snapshot, error) {
	snapshot, err := store.Load()
	if err != nil {
		return snapshot, err
	}
	next := newGeneration(snapshot)
	found := false
	receipt.Generation = next.Manifest.Generation
	for index, existing := range next.Manifest.Reviews {
		if existing.ID == receipt.ID {
			next.Manifest.Reviews[index] = receipt
			found = true
			break
		}
	}
	if !found {
		return snapshot, fmt.Errorf("review receipt not found")
	}
	return next, saveSnapshot(store, next)
}

// shortReviewDigits is how much of a review's ID names its directory. A review
// worktree's path counts against Windows' 260-character limit on every file in
// it, so the name stays short; the whole ID is still recorded in the receipt.
const shortReviewDigits = 8

// newReviewDirectory chooses the directory name for a new review: the lane name
// and the first digits of the ID, lengthened if that name is already taken.
func (e *Engine) newReviewDirectory(lane, id string) (string, error) {
	for digits := shortReviewDigits; digits <= len(id); digits += 4 {
		candidate := lane + "-" + id[:digits]
		if _, err := os.Lstat(filepath.Join(e.WorkRoot, ".paragit-reviews", candidate)); os.IsNotExist(err) {
			return candidate, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", model.Fail(3, "review-path-taken", "No free review directory name could be chosen")
}

// validateReviewPath proves a receipt owns the directory it names: it must be
// exactly <root>/.paragit-reviews/<lane>-<digits>, where the digits are a
// prefix of the receipt's own ID. That covers the short form and the 32-digit
// form older versions wrote, and nothing else.
func (e *Engine) validateReviewPath(snapshot model.Snapshot, receipt model.Review) error {
	if !model.ValidID(receipt.ID) {
		return model.Fail(3, "review-ownership-mismatch", "Review path does not match its receipt")
	}
	for digits := shortReviewDigits; digits <= len(receipt.ID); digits++ {
		if receipt.Path == filepath.Join(e.WorkRoot, ".paragit-reviews", snapshot.Manifest.Name+"-"+receipt.ID[:digits]) {
			return nil
		}
	}
	return model.Fail(3, "review-ownership-mismatch", "Review path does not match its receipt")
}
func (e *Engine) finishReview(ctx context.Context, store *state.Store, receipt model.Review) error {
	snapshot, err := store.Load()
	if err != nil {
		return err
	}
	if err = e.validateReviewPath(snapshot, receipt); err != nil {
		return err
	}
	_, err = os.Lstat(receipt.Path)
	resuming := err == nil
	if os.IsNotExist(err) {
		if _, err = e.Repository.Run(ctx, e.Repository.Root, nil, "worktree", "add", "--detach", "--no-checkout", receipt.Path, receipt.BaseCommit); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if err = e.verifyReviewGit(ctx, receipt, receipt.BaseCommit); err != nil {
		return err
	}
	root, err := e.openFileRoot(receipt.Path)
	if err != nil {
		return err
	}
	defer root.Close()
	if receipt.OwnedWrites && resuming {
		if err = removeReviewTemps(ctx, root, receipt); err != nil {
			return err
		}
	}
	reader, err := e.Repository.Reader(ctx)
	if err != nil {
		return err
	}
	defer reader.Close()
	// Only missing files or exact prior writes are resumable. External review
	// edits are never overwritten to make a receipt appear complete.
	present, err := reviewFilesOnDisk(ctx, root, receipt, "Unexpected file in interrupted review: ")
	if err != nil {
		return err
	}
	if err = compareReviewFiles(ctx, root, receipt, present, snapshot.Manifest.RespectExecutableBits, "Edited file in interrupted review: "); err != nil {
		return err
	}
	onDisk := make(map[string]bool, len(present))
	for _, name := range present {
		onDisk[name] = true
	}
	missing := []string{}
	for name := range receipt.Files {
		if !onDisk[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	if err = e.materializeReview(ctx, root, reader, store, receipt, missing); err != nil {
		return err
	}
	if err = e.verifyReviewFiles(ctx, receipt, snapshot.Manifest.RespectExecutableBits); err != nil {
		return err
	} // A missing index is expected for a newly added --no-checkout worktree.
	// An existing index must still represent the base; replay never erases staging.
	indexPath, indexErr := e.Repository.Run(ctx, receipt.Path, nil, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if indexErr != nil {
		return indexErr
	}
	if _, indexErr = os.Lstat(strings.TrimSpace(string(indexPath))); indexErr == nil {
		if _, indexErr = e.Repository.Run(ctx, receipt.Path, nil, "diff-index", "--cached", "--quiet", "--no-ext-diff", "--no-textconv", receipt.BaseCommit, "--"); indexErr != nil {
			var exit *exec.ExitError
			if !errors.As(indexErr, &exit) || exit.ExitCode() != 1 {
				return indexErr
			}
			return model.Fail(3, "review-index-changed", "Review staging changed; recovery will not overwrite it")
		}
	} else if !os.IsNotExist(indexErr) {
		return indexErr
	}
	if _, err = e.Repository.Run(ctx, receipt.Path, nil, "read-tree", receipt.BaseCommit); err != nil {
		return err
	}
	receipt.State = "prepared"
	_, err = replaceReview(store, receipt)
	return err
}

func removeReviewTemps(ctx context.Context, root *fsops.Root, receipt model.Review) error {
	if _, err := root.Lstat(fsops.WriteStagingDirectory(receipt.ID)); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	names := make([]string, 0, len(receipt.Files))
	for name := range receipt.Files {
		names = append(names, name)
	}
	return fsops.Parallel(ctx, len(names), func(index int) error {
		name := names[index]
		temporary := fsops.OwnedWritePath(receipt.ID, name)
		if err := root.Remove(temporary); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	})
}
func (e *Engine) verifyReviewGit(ctx context.Context, receipt model.Review, head string) error {
	root, err := e.openFileRoot(receipt.Path)
	if err != nil {
		return err
	}
	info, err := root.Lstat(".git")
	root.Close()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return model.Fail(3, "review-ownership-mismatch", "Review .git entry is not a regular gitfile")
	}
	repository, err := git.Open(ctx, receipt.Path)
	if err != nil {
		return err
	}
	if repository.Root != receipt.Path || repository.CommonDir != e.Repository.CommonDir {
		return model.Fail(3, "review-ownership-mismatch", "Review is not a worktree of the registered repository")
	}
	if body, symbolErr := repository.Run(ctx, receipt.Path, nil, "symbolic-ref", "-q", "HEAD"); symbolErr == nil || len(body) > 0 {
		return model.Fail(3, "review-head-attached", "Review HEAD was attached to a branch; ParaGit will not update it")
	}
	body, err := repository.Run(ctx, receipt.Path, nil, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(body)) != head {
		return model.Fail(3, "review-head-changed", "Review HEAD changed since preparation")
	}
	return nil
}
func (e *Engine) verifyLaneReceipt(ctx context.Context, opened *lane, receipt model.Review) error {
	if receipt.BaseCommit != opened.snapshot.Manifest.SyncedCommit || receipt.Generation != opened.snapshot.Manifest.Generation || len(opened.snapshot.Conflicts) > 0 {
		return model.Fail(3, "stale-review", "Lane generation or baseline changed; prepare a fresh review")
	}
	current, err := e.scan(ctx, opened)
	if err != nil {
		return err
	}
	keys := map[string]bool{}
	for name := range current {
		keys[name] = true
	}
	for name, recorded := range receipt.Files {
		if recorded.ObjectID == "" || project.Selected(opened.snapshot.Manifest.Selection, name) {
			keys[name] = true
		}
	}
	for name := range opened.snapshot.Baseline.Files {
		keys[name] = true
	}
	for name := range keys {
		if !current[name].Equal(receipt.Files[name]) {
			return model.Fail(3, "stale-review", "Lane content differs from the review receipt: "+name)
		}
	}
	return nil
}
func (e *Engine) verifyReviewFiles(ctx context.Context, receipt model.Review, respect bool) error {
	root, err := e.openFileRoot(receipt.Path)
	if err != nil {
		return err
	}
	defer root.Close()
	present, err := reviewFilesOnDisk(ctx, root, receipt, "Unexpected review file, including ignored files: ")
	if err != nil {
		return err
	}
	if err = compareReviewFiles(ctx, root, receipt, present, respect, "Review content changed: "); err != nil {
		return err
	}
	if len(present) != len(receipt.Files) {
		return model.Fail(3, "review-changed", "Review files were deleted")
	}
	return nil
}

// reviewFilesOnDisk lists the files in a review worktree and rejects any that
// the receipt does not account for. The Git metadata entry is ignored.
func reviewFilesOnDisk(ctx context.Context, root *fsops.Root, receipt model.Review, unexpected string) ([]string, error) {
	names := []string{}
	err := root.Walk(func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "." || name == ".git" || entry.IsDir() {
			return nil
		}
		if _, ok := receipt.Files[name]; !ok {
			return model.Fail(3, "review-changed", unexpected+name)
		}
		names = append(names, name)
		return nil
	})
	return names, err
}

// compareReviewFiles requires each named file to equal its receipt version.
func compareReviewFiles(ctx context.Context, root *fsops.Root, receipt model.Review, names []string, respect bool, changed string) error {
	return fsops.Parallel(ctx, len(names), func(index int) error {
		name := names[index]
		expected := receipt.Files[name]
		actual, _, err := state.ReadVersion(root, name, expected, respect)
		if err != nil {
			return err
		}
		if !expected.Equal(actual) {
			return model.Fail(3, "review-changed", changed+name)
		}
		return nil
	})
}

// writeLargeReviewFile writes one large file into the review worktree. A file
// that came from Git is streamed from its object; one the lane added or changed
// has no object yet, so it is streamed from the lane file. Either way the bytes
// are verified against the receipt's hash as they pass, so a lane file edited
// since the review was prepared is refused instead of copied.
func (e *Engine) writeLargeReviewFile(ctx context.Context, review *fsops.Root, reader *git.Reader, store *state.Store, name, tempID string, version model.FileVersion) error {
	mode := os.FileMode(version.Mode)
	if version.ObjectID != "" {
		return review.WriteAtomicFromWithTemp(name, mode, version.Size, version.Hash, tempID, func(w io.Writer) error {
			_, err := reader.Stream(version.ObjectID, &contextWriter{ctx: ctx, w: w})
			return err
		})
	}
	info, err := store.Root.Lstat(name)
	if err != nil {
		return err
	}
	file, err := store.Root.OpenRegular(name, info)
	if err != nil {
		return err
	}
	defer file.Close()
	return review.WriteAtomicFromWithTemp(name, mode, version.Size, version.Hash, tempID, func(w io.Writer) error {
		_, copyErr := io.CopyBuffer(&contextWriter{ctx: ctx, w: w}, file, make([]byte, 1<<20))
		return copyErr
	})
}

// materializeReview writes the named receipt files into the review worktree.
// Blobs come from Git through one sequential pipe, one bounded chunk at a time,
// and are written concurrently.
func (e *Engine) materializeReview(ctx context.Context, root *fsops.Root, reader *git.Reader, store *state.Store, receipt model.Review, names []string) error {
	token := ""
	if receipt.OwnedWrites {
		token = receipt.ID
		if len(names) != 0 {
			if err := root.StartWriteStaging(token); err != nil {
				return err
			}
		}
	}
	// Windows needs the final directory to exist when it creates a
	// directory symlink. Establish all regular-file parents before links.
	files := make([]string, 0, len(names))
	var links []string
	for _, name := range names {
		if receipt.Files[name].Kind == model.Symlink {
			links = append(links, name)
		} else {
			files = append(files, name)
		}
	}
	if err := e.writeReviewChunks(ctx, root, reader, store, receipt, files, 0, len(names)); err != nil {
		return err
	}
	for _, linkName := range links {
		if dir := path.Dir(linkName); dir != "." {
			if err := root.MkdirAll(dir, 0700); err != nil {
				return err
			}
		}
	}
	linkTargets := map[string]string{}
	if len(links) > 1 {
		for _, linkName := range links {
			v := receipt.Files[linkName]
			if !v.Large() {
				if body, err := versionBody(reader, store, v); err == nil {
					linkTargets[linkName] = string(body)
				}
			}
		}
	}
	waves := state.OrderLinkWaves(links, func(s string) string { return s }, func(s string) (string, bool) {
		target, ok := linkTargets[s]
		return target, ok
	})
	written := len(files)
	for _, wave := range waves {
		if err := e.writeReviewChunks(ctx, root, reader, store, receipt, wave, written, len(names)); err != nil {
			return err
		}
		written += len(wave)
	}
	if token != "" {
		return root.FinishWriteStaging(token)
	}
	return nil
}

func (e *Engine) writeReviewChunks(ctx context.Context, root *fsops.Root, reader *git.Reader, store *state.Store, receipt model.Review, names []string, offset, count int) error {
	const chunkFiles, chunkBytes = 256, 32 << 20
	token := ""
	if receipt.OwnedWrites {
		token = receipt.ID
	}
	for start := 0; start < len(names); {
		if err := ctx.Err(); err != nil {
			return err
		}
		reportProgress(ctx, "Preparing review files", offset+start, count)
		bodies := [][]byte{}
		large := []string{}
		var total int64
		end := start
		for end < len(names) && end-start < chunkFiles && (end == start || total < chunkBytes) {
			version := receipt.Files[names[end]]
			if version.Large() {
				// Streamed below, one at a time, never held in memory.
				large = append(large, names[end])
				bodies = append(bodies, nil)
				end++
				continue
			}
			body, err := versionBody(reader, store, version)
			if err != nil {
				return err
			}
			bodies = append(bodies, body)
			total += int64(len(body))
			end++
		}
		if err := fsops.Parallel(ctx, end-start, func(index int) error {
			name := names[start+index]
			version := receipt.Files[name]
			if version.Large() {
				return nil
			}
			staging := fsops.OwnedWritePath(token, name)
			if version.Kind == model.Symlink {
				return root.ReplaceSymlinkWithTemp(name, string(bodies[index]), false, staging)
			}
			return root.WriteAtomicWithTemp(name, eol.ToLane(bodies[index], version.Eol), os.FileMode(version.Mode), staging)
		}); err != nil {
			return err
		}
		for _, name := range large {
			if err := e.writeLargeReviewFile(ctx, root, reader, store, name, fsops.OwnedWritePath(token, name), receipt.Files[name]); err != nil {
				return err
			}
		}
		start = end
	}
	return nil
}
