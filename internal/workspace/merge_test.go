package workspace

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"paragit/internal/fsops"
	"paragit/internal/model"
	"paragit/internal/state"
	"paragit/internal/testutil"
)

func TestReviewWritesLateDirectoryBeforeEarlySymlink(t *testing.T) {
	root, err := fsops.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err = root.ProbeSymlink(); err != nil {
		t.Skipf("source symlinks unavailable: %v", err)
	}
	source, err := fsops.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	store := state.New(source)
	fileBody, linkBody := []byte("payload"), []byte("z-directory")
	for _, body := range [][]byte{fileBody, linkBody} {
		if _, err = store.PutBlob(body); err != nil {
			t.Fatal(err)
		}
	}
	receipt := model.Review{
		ID: "0123456789abcdef0123456789abcdef", OwnedWrites: true,
		Files: map[string]model.FileVersion{"a-link": model.Version(model.Symlink, 0120000, linkBody)},
	}
	fileVersion := model.Version(model.Regular, 0644, fileBody)
	names := []string{"a-link"}
	for i := 0; i < 256; i++ {
		name := fmt.Sprintf("filler-%03d.txt", i)
		names = append(names, name)
		receipt.Files[name] = fileVersion
	}
	const last = "z-directory/file.txt"
	names = append(names, last)
	receipt.Files[last] = fileVersion
	var checked bool
	ctx := WithProgress(t.Context(), func(_ string, complete, total int) {
		if complete == total-1 {
			if _, err := root.Lstat(last); err != nil {
				t.Errorf("late directory was not ready for the link: %v", err)
			}
			checked = true
		}
	})
	if err = (&Engine{}).materializeReview(ctx, root, nil, store, receipt, names); err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Fatal("no progress boundary separated regular files from links")
	}
	if got, readErr := os.ReadFile(filepath.Join(root.Path, "a-link", "file.txt")); readErr != nil || string(got) != string(fileBody) {
		t.Fatalf("review directory symlink is unusable: %q %v", got, readErr)
	}
}

func gitAt(t *testing.T, directory string, args ...string) string {
	t.Helper()
	c := exec.Command("git", append([]string{"-C", directory}, args...)...)
	b, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, b)
	}
	return strings.TrimSpace(string(b))
}
func TestWorktreeFreeMergeAndCommit(t *testing.T) {
	r, e, lane := fixtureLane(t)
	if err := os.WriteFile(filepath.Join(lane, "b.txt"), []byte("worktree-free change\n"), 0644); err != nil {
		t.Fatal(err)
	}
	beforeWorktrees := r.Git("worktree", "list", "--porcelain")
	review, err := e.Merge(context.Background(), "task", MergeOptions{}, false)
	if err != nil || review.Review == nil {
		t.Fatalf("worktree-free merge failed: %+v %v", review, err)
	}
	if review.Review.Path != "" || review.Review.Worktree {
		t.Fatalf("default merge should not create a review worktree: %+v", review.Review)
	}
	if afterWorktrees := r.Git("worktree", "list", "--porcelain"); afterWorktrees != beforeWorktrees {
		t.Fatalf("default merge created a git worktree:\n%s", afterWorktrees)
	}
	committed, err := e.Merge(context.Background(), "task", MergeOptions{Commit: true, Approve: true, ReviewID: review.Review.ID, Message: "Worktree-free commit"}, false)
	if err != nil || committed.Review == nil || committed.Review.State != "committed" || committed.Review.Commit == "" {
		t.Fatalf("commit worktree-free review failed: %+v %v", committed, err)
	}
	if got := r.Git("show", committed.Review.Commit+":b.txt"); got != "worktree-free change" {
		t.Fatalf("committed content mismatch: %q", got)
	}
	if got := r.Git("rev-parse", "refs/paragit/"+committed.Workspace.ID+"/"+committed.Review.Commit); got != committed.Review.Commit {
		t.Fatalf("worktree-free review commit is not retained: %q", got)
	}
}
func TestReviewAndExplicitCommitPreserveDirtyMainCheckout(t *testing.T) {
	r, e, lane := fixtureLane(t)
	os.WriteFile(filepath.Join(lane, "b.txt"), []byte("agent contribution\n"), 0644)
	r.Write("a.txt", "human staged edit\n")
	r.Git("add", "a.txt")
	r.Write("untracked.txt", "human local file\n")
	head := r.Git("rev-parse", "HEAD")
	symbolic := r.Git("symbolic-ref", "HEAD")
	indexBefore, _ := os.ReadFile(filepath.Join(r.Path, ".git", "index"))
	review, err := e.Merge(context.Background(), "task", MergeOptions{Worktree: true}, false)
	if err != nil || review.Review == nil {
		t.Fatal(review, err)
	}
	if gitAt(t, review.Review.Path, "rev-parse", "HEAD") != head {
		t.Fatal("default merge created commit")
	}
	if gitAt(t, review.Review.Path, "diff", "--cached", "--name-only") != "" {
		t.Fatal("review staged changes")
	}
	if !strings.Contains(gitAt(t, review.Review.Path, "diff", "--name-only"), "b.txt") {
		t.Fatal("contribution missing")
	}
	committed, err := e.Merge(context.Background(), "task", MergeOptions{Commit: true, Approve: true, ReviewID: review.Review.ID, Message: "Reviewed contribution"}, false)
	if err != nil || committed.Review == nil || committed.Review.State != "committed" {
		t.Fatal(committed, err)
	}
	if gitAt(t, review.Review.Path, "status", "--porcelain") != "" {
		t.Fatal("committed review is not clean")
	}
	indexAfter, _ := os.ReadFile(filepath.Join(r.Path, ".git", "index"))
	if !bytes.Equal(indexBefore, indexAfter) || r.Git("rev-parse", "HEAD") != head || r.Git("symbolic-ref", "HEAD") != symbolic {
		t.Fatal("main HEAD/index changed")
	}
	b, _ := os.ReadFile(filepath.Join(r.Path, "a.txt"))
	if string(b) != "human staged edit\n" {
		t.Fatal("human edit changed")
	}
}
func TestMergeReconcilesUpstreamBeforePreparingReview(t *testing.T) {
	r, e, lane := fixtureLane(t)
	os.WriteFile(filepath.Join(lane, "a.txt"), []byte("LOCAL\nsecond\nthird\nfourth\nfifth\n"), 0644)
	r.Write("a.txt", "first\nsecond\nthird\nfourth\nUPSTREAM\n")
	r.Commit("upstream")
	report, err := e.Merge(context.Background(), "task", MergeOptions{Worktree: true}, false)
	if err != nil || report.Review == nil {
		t.Fatal(report, err)
	}
	b, _ := os.ReadFile(filepath.Join(report.Review.Path, "a.txt"))
	if string(b) != "LOCAL\nsecond\nthird\nfourth\nUPSTREAM\n" {
		t.Fatal("review reverted upstream", string(b))
	}
}
func TestCommitRejectsChangedReviewAndMissingApproval(t *testing.T) {
	_, e, lane := fixtureLane(t)
	os.WriteFile(filepath.Join(lane, "b.txt"), []byte("local\n"), 0644)
	report, err := e.Merge(context.Background(), "task", MergeOptions{Worktree: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.Merge(context.Background(), "task", MergeOptions{Commit: true, ReviewID: report.Review.ID, Message: "test"}, false); err == nil {
		t.Fatal("approval not required")
	}
	os.WriteFile(filepath.Join(report.Review.Path, "b.txt"), []byte("later review edit\n"), 0644)
	if _, err = e.Merge(context.Background(), "task", MergeOptions{Commit: true, Approve: true, ReviewID: report.Review.ID, Message: "test"}, false); err == nil {
		t.Fatal("changed review silently approved")
	}
}

func TestMergeDoesNotReuseAnEditedReview(t *testing.T) {
	_, e, lane := fixtureLane(t)
	os.WriteFile(filepath.Join(lane, "b.txt"), []byte("local\n"), 0644)
	first, err := e.Merge(context.Background(), "task", MergeOptions{Worktree: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(first.Review.Path, "b.txt"), []byte("human review edit\n"), 0644)
	repeated, err := e.Merge(context.Background(), "task", MergeOptions{Worktree: true}, false)
	if err == nil && repeated.Review != nil && repeated.Review.ID == first.Review.ID {
		t.Fatal("edited review reported as unchanged")
	}
	body, _ := os.ReadFile(filepath.Join(first.Review.Path, "b.txt"))
	if string(body) != "human review edit\n" {
		t.Fatal("review edit was overwritten")
	}
}

func TestCommitRecoveryPreservesNewStagedChanges(t *testing.T) {
	_, e, lane := fixtureLane(t)
	os.WriteFile(filepath.Join(lane, "b.txt"), []byte("local\n"), 0644)
	report, err := e.Merge(context.Background(), "task", MergeOptions{Worktree: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	receipt := *report.Review
	tree := gitAt(t, receipt.Path, "rev-parse", "HEAD^{tree}")
	receipt.Commit = gitAt(t, receipt.Path, "commit-tree", tree, "-p", receipt.BaseCommit, "-m", "fixture pending")
	receipt.State = "committing"
	opened, err := e.openLane(t.Context(), "task")
	if err != nil {
		t.Fatal(err)
	}
	defer opened.close()
	if _, err = replaceReview(opened.store, receipt); err != nil {
		t.Fatal(err)
	}
	gitAt(t, receipt.Path, "read-tree", "--empty")
	indexTree := gitAt(t, receipt.Path, "write-tree")
	if err = e.finishCommit(context.Background(), opened.store, receipt); err == nil {
		t.Fatal("recovery replaced later staged changes")
	}
	if got := gitAt(t, receipt.Path, "write-tree"); got != indexTree {
		t.Fatal("index changed during rejected recovery")
	}
	if got := gitAt(t, receipt.Path, "rev-parse", "HEAD"); got != receipt.BaseCommit {
		t.Fatal("HEAD advanced during rejected recovery")
	}
}

func TestPreparationRecoveryPreservesNewStagedChanges(t *testing.T) {
	_, e, lane := fixtureLane(t)
	if err := os.WriteFile(filepath.Join(lane, "b.txt"), []byte("local\n"), 0644); err != nil {
		t.Fatal(err)
	}
	report, err := e.Merge(context.Background(), "task", MergeOptions{Worktree: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	receipt := *report.Review
	opened, err := e.openLane(t.Context(), "task")
	if err != nil {
		t.Fatal(err)
	}
	defer opened.close()
	receipt.State = "preparing"
	if _, err = replaceReview(opened.store, receipt); err != nil {
		t.Fatal(err)
	}
	gitAt(t, receipt.Path, "add", "b.txt")
	indexTree := gitAt(t, receipt.Path, "write-tree")
	if _, err = e.Recover(context.Background(), "task", false); err == nil {
		t.Fatal("recovery discarded staging added after review preparation")
	}
	if got := gitAt(t, receipt.Path, "write-tree"); got != indexTree {
		t.Fatal("recovery changed staged contribution")
	}
}

func TestDeletedAdditionInvalidatesReviewReceiptAndUnselectedRepoFilesReuseCleanly(t *testing.T) {
	r := testutil.NewRepository(t)
	r.Write("src/app/main.go", "package app\n")
	r.Write("docs/readme.md", "unselected tracked file\n")
	r.Commit("base")
	e, err := New(t.Context(), r.Path, filepath.Join(r.Parent, "lanes"))
	if err != nil {
		t.Fatal(err)
	}
	created, err := e.Create(t.Context(), "task", CreateOptions{AllowTempRoot: true, Projects: []string{"src/app"}}, false)
	if err != nil {
		t.Fatal(err)
	}
	lane := created.Workspace.Path
	if err = os.WriteFile(filepath.Join(lane, "src", "app", "main.go"), []byte("package app\n// edited\n"), 0644); err != nil {
		t.Fatal(err)
	}
	mistake := filepath.Join(lane, "src", "app", "mistake.txt")
	if err = os.WriteFile(mistake, []byte("unintended\n"), 0644); err != nil {
		t.Fatal(err)
	}
	first, err := e.Merge(t.Context(), "task", MergeOptions{Worktree: true}, false)
	if err != nil || first.Review == nil {
		t.Fatalf("first review failed: %+v %v", first, err)
	}
	reused, err := e.Merge(t.Context(), "task", MergeOptions{Worktree: true}, false)
	if err != nil || reused.Review == nil || reused.Review.ID != first.Review.ID {
		t.Fatalf("unchanged partial-selection review should be reused: %+v %v", reused, err)
	}
	if reused.Workspace == nil || reused.Generation == 0 {
		t.Fatalf("reused review report missing workspace/generation: %+v", reused)
	}
	if err = os.Remove(mistake); err != nil {
		t.Fatal(err)
	}
	second, err := e.Merge(t.Context(), "task", MergeOptions{Worktree: true}, false)
	if err != nil || second.Review == nil {
		t.Fatalf("second review failed: %+v %v", second, err)
	}
	if second.Review.ID == first.Review.ID {
		t.Fatalf("reused stale review receipt %s after deleting added file", first.Review.ID)
	}
	committed, err := e.Merge(t.Context(), "task", MergeOptions{Commit: true, Approve: true, ReviewID: second.Review.ID, Message: "clean review"}, false)
	if err != nil || committed.Review == nil {
		t.Fatalf("commit second review failed: %+v %v", committed, err)
	}
	if _, showErr := e.Repository.Run(t.Context(), r.Path, nil, "cat-file", "-e", committed.Review.Commit+":src/app/mistake.txt"); showErr == nil {
		t.Fatal("deleted file leaked into committed review")
	}
}
