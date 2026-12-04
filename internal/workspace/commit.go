package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"paragit/internal/fsops"
	"paragit/internal/git"
	"paragit/internal/model"
	"paragit/internal/state"
)

// requireGitIdentity checks, before any object or receipt is written, that Git
// can name an author and committer. A fresh machine, container or WSL distro
// often has neither, and the failure should say how to fix it and leave the
// prepared review untouched so the same receipt can be approved afterwards.
func (e *Engine) requireGitIdentity(ctx context.Context, directory string) error {
	for _, variable := range []string{"GIT_AUTHOR_IDENT", "GIT_COMMITTER_IDENT"} {
		if _, err := e.Repository.Run(ctx, directory, nil, "var", variable); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return model.Fail(3, "git-identity-missing", "Git has no author/committer identity, so the review cannot be committed. Set one with git config --global user.name \"Your Name\" and git config --global user.email you@example.com, or export GIT_AUTHOR_NAME, GIT_AUTHOR_EMAIL, GIT_COMMITTER_NAME and GIT_COMMITTER_EMAIL for the ParaGit process. The prepared review is unchanged; approve the same receipt again afterwards.")
		}
	}
	return nil
}

// hashLargeReviewFile stores one large review file in Git by streaming it to
// git hash-object. The bytes Git receives are hashed on the way and compared
// with the receipt, so a file edited after approval is refused rather than
// committed, and nothing larger than one buffer is ever held in memory.
func (e *Engine) hashLargeReviewFile(ctx context.Context, root *fsops.Root, directory, name string, version model.FileVersion) (string, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return "", err
	}
	file, err := root.OpenRegular(name, info)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hasher := sha256.New()
	counted := &countingReader{reader: io.TeeReader(file, hasher)}
	out, err := e.Repository.RunReader(ctx, directory, counted, "hash-object", "-w", "--no-filters", "--stdin")
	if err != nil {
		return "", err
	}
	if counted.n != version.Size || hex.EncodeToString(hasher.Sum(nil)) != version.Hash {
		return "", model.Fail(3, "review-changed", "Review changed while committing: "+name)
	}
	return strings.TrimSpace(string(out)), nil
}

type countingReader struct {
	reader io.Reader
	n      int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.reader.Read(p)
	c.n += int64(n)
	return n, err
}

func (e *Engine) commitReview(ctx context.Context, name string, options MergeOptions, dryRun bool) (Report, error) {
	report := Report{Command: "merge"}
	if len(options.Message) > 65536 || strings.ContainsRune(options.Message, 0) || !utf8.ValidString(options.Message) {
		return report, model.Fail(2, "invalid-message", "Commit message must be nonempty UTF-8 text under 64 KiB without NUL")
	}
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
	var receipt *model.Review
	for _, r := range opened.snapshot.Manifest.Reviews {
		if r.ID == options.ReviewID {
			copy := r
			receipt = &copy
			break
		}
	}
	if receipt == nil || receipt.State != "prepared" {
		return report, model.Fail(3, "review-not-prepared", "No prepared review matches this receipt")
	}
	if receipt.Path != "" {
		if err = e.validateReviewPath(opened.snapshot, *receipt); err != nil {
			return report, err
		}
	}
	if err = e.verifyLaneReceipt(ctx, opened, *receipt); err != nil {
		return report, err
	}
	gitDir := e.Repository.Root
	if receipt.Path != "" {
		if err = e.verifyReviewGit(ctx, *receipt, receipt.BaseCommit); err != nil {
			return report, err
		}
		if err = e.verifyReviewFiles(ctx, *receipt, opened.snapshot.Manifest.RespectExecutableBits); err != nil {
			return report, err
		}
		if _, err = e.Repository.Run(ctx, receipt.Path, nil, "diff-index", "--cached", "--quiet", "--no-ext-diff", "--no-textconv", receipt.BaseCommit, "--"); err != nil {
			return report, model.Fail(3, "review-index-changed", "Review staging changed; ParaGit will not overwrite it")
		}
		gitDir = receipt.Path
	}
	if err = e.requireGitIdentity(ctx, gitDir); err != nil {
		return report, err
	}
	effects := []string{"Commit exactly the approved review using an isolated Git index", "Advance only the detached review HEAD; never main or a remote"}
	if receipt.Path == "" {
		effects = []string{"Commit exactly the approved review using an isolated Git index without creating a worktree", "Create an unattached commit object; never advance main or a remote"}
	}
	report.Plan = &Plan{Action: "commit-review", Effects: effects}
	if dryRun {
		report.Message = "Commit approval validated without creating Git objects, refs or metadata."
		return report, nil
	}
	directory, err := os.MkdirTemp("", "paragit-index-")
	if err != nil {
		return report, err
	}
	defer os.RemoveAll(directory)
	index := filepath.Join(directory, "index")
	root := opened.root
	if receipt.Path != "" {
		var openErr error
		root, openErr = e.openFileRoot(receipt.Path)
		if openErr != nil {
			return report, openErr
		}
		defer root.Close()
	}
	names := []string{}
	for filename := range receipt.Files {
		names = append(names, filename)
	}
	sort.Strings(names)
	var indexEntries bytes.Buffer
	baseTreeFlag := "--empty"
	if receipt.Path == "" {
		baseTreeFlag = receipt.BaseCommit
		zeroOID := strings.Repeat("0", len(receipt.BaseCommit))
		deleted := []string{}
		for filename := range opened.snapshot.Baseline.Files {
			if _, ok := receipt.Files[filename]; !ok {
				deleted = append(deleted, filename)
			}
		}
		sort.Strings(deleted)
		for _, filename := range deleted {
			fmt.Fprintf(&indexEntries, "0 %s\t%s%c", zeroOID, filename, 0)
		}
	}
	for _, filename := range names {
		version := receipt.Files[filename]
		oid := version.ObjectID
		if oid == "" && version.Large() {
			stored, hashErr := e.hashLargeReviewFile(ctx, root, gitDir, filename, version)
			if hashErr != nil {
				return report, hashErr
			}
			oid = stored
		}
		if oid == "" {
			actual, body, readErr := state.ReadVersion(root, filename, version, opened.snapshot.Manifest.RespectExecutableBits)
			if readErr != nil {
				return report, readErr
			}
			if !actual.Equal(version) {
				return report, model.Fail(3, "review-changed", "Review changed while committing")
			}
			hashed, hashErr := e.Repository.Run(ctx, gitDir, body, "hash-object", "-w", "--no-filters", "--stdin")
			if hashErr != nil {
				return report, hashErr
			}
			oid = strings.TrimSpace(string(hashed))
		}
		if !git.ValidObjectID(oid) {
			return report, fmt.Errorf("invalid review object ID")
		}
		mode := uint32(0100644)
		if version.Kind == model.Symlink {
			mode = 0120000
		} else if version.Mode == 0755 {
			mode = 0100755
		}
		fmt.Fprintf(&indexEntries, "%o %s\t%s%c", mode, oid, filename, 0)
	}
	if _, err = e.Repository.RunIndex(ctx, gitDir, index, nil, "read-tree", baseTreeFlag); err != nil {
		return report, err
	}
	if _, err = e.Repository.RunIndex(ctx, gitDir, index, indexEntries.Bytes(), "update-index", "-z", "--index-info"); err != nil {
		return report, err
	}
	tree, err := e.Repository.RunIndex(ctx, gitDir, index, nil, "write-tree")
	if err != nil {
		return report, err
	}
	treeID := strings.TrimSpace(string(tree))
	if !git.ValidObjectID(treeID) {
		return report, fmt.Errorf("invalid review tree ID")
	}
	commit, err := e.Repository.Run(ctx, gitDir, []byte(options.Message+"\n"), "commit-tree", treeID, "-p", receipt.BaseCommit)
	if err != nil {
		return report, fmt.Errorf("configure Git author identity before committing: %w", err)
	}
	receipt.Commit = strings.TrimSpace(string(commit))
	if !git.ValidObjectID(receipt.Commit) {
		return report, fmt.Errorf("invalid commit ID")
	}
	if receipt.Path == "" {
		if err = e.Repository.Pin(ctx, opened.snapshot.Manifest.ID, receipt.Commit); err != nil {
			return report, fmt.Errorf("retain the approved worktree-free commit: %w", err)
		}
		receipt.State = "committed"
		if _, err = replaceReview(opened.store, *receipt); err != nil {
			return report, err
		}
	} else {
		receipt.State = "committing"
		if _, err = replaceReview(opened.store, *receipt); err != nil {
			return report, err
		}
		if err = e.finishCommit(ctx, opened.store, *receipt); err != nil {
			return report, fmt.Errorf("commit recovery receipt preserved; run recover: %w", err)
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
	if receipt.Path == "" {
		report.Message = "Approved review committed to " + receipt.Commit + " without a review worktree. Main was not changed and nothing was pushed."
	} else {
		report.Message = "Approved review committed on its detached HEAD. Main was not changed and nothing was pushed."
	}
	return report, nil
}
func (e *Engine) finishCommit(ctx context.Context, store *state.Store, receipt model.Review) error {
	snapshot, err := store.Load()
	if err != nil {
		return err
	}
	if receipt.Path == "" {
		receipt.State = "committed"
		_, err = replaceReview(store, receipt)
		return err
	}
	if err = e.validateReviewPath(snapshot, receipt); err != nil {
		return err
	}
	if !git.ValidObjectID(receipt.Commit) {
		return fmt.Errorf("invalid pending commit")
	}
	if err = e.verifyReviewFiles(ctx, receipt, snapshot.Manifest.RespectExecutableBits); err != nil {
		return err
	}
	current, err := e.Repository.Run(ctx, receipt.Path, nil, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return err
	}
	head := strings.TrimSpace(string(current))
	if head != receipt.BaseCommit && head != receipt.Commit {
		return model.Fail(3, "review-head-changed", "Review HEAD diverged during commit recovery")
	}
	if err = e.verifyReviewGit(ctx, receipt, head); err != nil {
		return err
	}
	// Replay may encounter the old or already updated index, never an unrelated
	// staging state created after approval.
	_, baseIndexErr := e.Repository.Run(ctx, receipt.Path, nil, "diff-index", "--cached", "--quiet", "--no-ext-diff", "--no-textconv", receipt.BaseCommit, "--")
	if baseIndexErr != nil {
		if _, err = e.Repository.Run(ctx, receipt.Path, nil, "diff-index", "--cached", "--quiet", "--no-ext-diff", "--no-textconv", receipt.Commit, "--"); err != nil {
			return model.Fail(3, "review-index-changed", "Review staging changed during recovery; it was preserved")
		}
	}
	if head == receipt.BaseCommit {
		if _, err = e.Repository.Run(ctx, receipt.Path, nil, "update-ref", "--no-deref", "HEAD", receipt.Commit, receipt.BaseCommit); err != nil {
			return err
		}
	}
	if _, err = e.Repository.Run(ctx, receipt.Path, nil, "read-tree", receipt.Commit); err != nil {
		return err
	}
	receipt.State = "committed"
	_, err = replaceReview(store, receipt)
	return err
}
