package workspace

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"paragit/internal/fsops"
	"paragit/internal/model"
	"paragit/internal/state"
)

func TestQuarantinePreservesAReplacementForDiscardableOutput(t *testing.T) {
	r, e, _ := fixtureLane(t)
	const id = "0123456789abcdef0123456789abcdef"
	record := registration{
		ID: id, Name: "fixture", Phase: "deleting", Path: filepath.Join(e.WorkRoot, "fixture"),
		Quarantine:     filepath.Join(e.WorkRoot, ".paragit-trash-"+id),
		DeleteFiles:    map[string]model.FileVersion{"output.bin": {Kind: model.Regular}},
		DeleteVolatile: []string{"output.bin"},
	}
	registry, lock, err := e.rootLock()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	defer lock.Close()
	if err = registry.MkdirAll(filepath.Base(record.Quarantine), 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(r.Parent, "external-output")
	if err = os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	quarantine, err := fsops.OpenRoot(record.Quarantine)
	if err != nil {
		t.Fatal(err)
	}
	if err = quarantine.ReplaceDirectoryLink("output.bin", target); err != nil {
		quarantine.Close()
		t.Fatal(err)
	}
	quarantine.Close()
	if err = e.finishDeletion(t.Context(), registry, record); failureCode(t, err) != "quarantine-changed" ||
		!strings.Contains(err.Error(), "output.bin") {
		t.Fatalf("expected the replacement to block quarantine cleanup: %v", err)
	}
	if _, err = os.Readlink(filepath.Join(record.Quarantine, "output.bin")); err != nil {
		t.Fatalf("the replacement was removed: %v", err)
	}
}

func TestCreationRecoversFromRegistrationBeforeAnyLaneFiles(t *testing.T) {
	_, e, lane := fixtureLane(t)
	opened, err := e.openLane(t.Context(), "task")
	if err != nil {
		t.Fatal(err)
	}
	record, seed := opened.record, opened.snapshot
	opened.close()
	record.Phase, record.Seed = "creating", &seed
	registry, lock, err := e.rootLock()
	if err != nil {
		t.Fatal(err)
	}
	if err = saveRegistration(registry, record); err != nil {
		t.Fatal(err)
	}
	lock.Close()
	registry.Close()
	if err = os.RemoveAll(lane); err != nil {
		t.Fatal(err)
	}
	if _, err = e.Recover(context.Background(), "task", false); err != nil {
		t.Fatal(err)
	}
	report, err := e.Status(context.Background(), "task")
	if err != nil || len(report.Changes) != 0 {
		t.Fatal(report, err)
	}
	if body, err := os.ReadFile(filepath.Join(lane, "b.txt")); err != nil || string(body) != "base\n" {
		t.Fatal(string(body), err)
	}
}
func TestQuarantinedDeletionResumesWithoutFollowingSharedTargets(t *testing.T) {
	e, _, cache := sharingFixture(t)
	if _, err := e.Share(context.Background(), "daily", "packages", cache, "fixture", true, false); err != nil {
		t.Fatal(err)
	}
	opened, err := e.openLane(t.Context(), "daily")
	if err != nil {
		t.Fatal(err)
	}
	record := opened.record
	record.Phase = "deleting"
	record.Quarantine = filepath.Join(e.WorkRoot, ".paragit-trash-"+record.ID)
	record.DeleteFiles = map[string]model.FileVersion{}
	err = opened.root.Walk(func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name == "." {
			return nil
		}
		if entry.IsDir() {
			record.DeleteDirs = append(record.DeleteDirs, name)
			return nil
		}
		version, _, err := state.ReadVersion(opened.root, name, model.FileVersion{}, true)
		if err != nil {
			return err
		}
		record.DeleteFiles[name] = version
		return nil
	})
	opened.close()
	if err != nil {
		t.Fatal(err)
	}
	registry, lock, err := e.rootLock()
	if err != nil {
		t.Fatal(err)
	}
	if err = saveRegistration(registry, record); err != nil {
		t.Fatal(err)
	}
	if err = registry.Rename(record.Name, filepath.Base(record.Quarantine)); err != nil {
		t.Fatal(err)
	}
	lock.Close()
	registry.Close()
	if err = os.Remove(filepath.Join(record.Quarantine, "A", "Source.cs")); err != nil {
		t.Fatal(err)
	}
	if _, err = e.Recover(context.Background(), "daily", false); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(record.Quarantine); !os.IsNotExist(err) {
		t.Fatal("quarantine remains")
	}
	if body, err := os.ReadFile(filepath.Join(cache, "preserve.txt")); err != nil || string(body) != "shared content" {
		t.Fatal("shared target changed", err)
	}
}
func TestInterruptedReviewPreparationRestoresMissingFiles(t *testing.T) {
	_, e, lane := fixtureLane(t)
	local := []byte("local\n")
	if err := os.WriteFile(filepath.Join(lane, "b.txt"), local, 0644); err != nil {
		t.Fatal(err)
	}
	report, err := e.Merge(context.Background(), "task", MergeOptions{Worktree: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := e.openLane(t.Context(), "task")
	if err != nil {
		t.Fatal(err)
	}
	receipt := *report.Review
	receipt.State = "preparing"
	if _, err = opened.store.PutBlob(local); err != nil {
		t.Fatal(err)
	}
	if _, err = replaceReview(opened.store, receipt); err != nil {
		t.Fatal(err)
	}
	opened.close()
	if err = os.Remove(filepath.Join(receipt.Path, "b.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err = e.Recover(context.Background(), "task", false); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(filepath.Join(receipt.Path, "b.txt")); err != nil || string(body) != string(local) {
		t.Fatal(string(body), err)
	}
}

func TestDestroyForceDiscardsUnrecoverableReadyAndDeletingLanes(t *testing.T) {
	// 1. Unrecoverable ready lane (journal + conflicting edit blocking Recover)
	_, e1, lane1 := fixtureLane(t)
	opened1, err := e1.openLane(t.Context(), "task")
	if err != nil {
		t.Fatal(err)
	}
	next1 := newGeneration(opened1.snapshot)
	tx, err := opened1.store.Begin(next1)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Add("a.txt", opened1.snapshot.Baseline.Files["a.txt"], model.Version(model.Regular, 0644, []byte("planned\n")), []byte("planned\n"), false); err != nil {
		t.Fatal(err)
	}
	if err = tx.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	opened1.close()
	if err = os.WriteFile(filepath.Join(lane1, "a.txt"), []byte("user edit\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// Make a read-only artifact inside the lane to verify Force cleans 0444 files too.
	roDir := filepath.Join(lane1, "rocache")
	if err = os.MkdirAll(roDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(roDir, "mod.go"), []byte("package mod\n"), 0444); err != nil {
		t.Fatal(err)
	}
	if _, err = e1.Recover(t.Context(), "task", false); failureCode(t, err) != "file-changed" {
		t.Fatalf("expected file-changed from Recover, got %v", err)
	}
	if _, err = e1.Destroy(t.Context(), "task", true, false); err != nil {
		t.Fatalf("Destroy --force must discard unrecoverable ready lane: %v", err)
	}
	if _, err = os.Lstat(lane1); !os.IsNotExist(err) {
		t.Fatalf("lane1 still exists: %v", err)
	}

	// 2. Stuck deleting lane (quarantine-changed blocking Recover)
	_, e2, lane2 := fixtureLane(t)
	cacheDir := filepath.Join(t.TempDir(), "shared-cache")
	if err = os.MkdirAll(cacheDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(cacheDir, "keep.txt"), []byte("shared"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = e2.Share(t.Context(), "task", "deps", cacheDir, "fixture", true, false); err != nil {
		t.Fatal(err)
	}
	opened2, err := e2.openLane(t.Context(), "task")
	if err != nil {
		t.Fatal(err)
	}
	record := opened2.record
	opened2.close()
	record.Phase = "deleting"
	record.Force = false
	record.Quarantine = filepath.Join(e2.WorkRoot, ".paragit-trash-"+record.ID)
	record.DeleteFiles = map[string]model.FileVersion{"deps": {Kind: model.Symlink}}
	record.DeleteVolatile = []string{"deps"}
	if err = os.Rename(lane2, record.Quarantine); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(record.Quarantine, "intruder.txt"), []byte("surprise"), 0600); err != nil {
		t.Fatal(err)
	}
	reg, regLock, err := e2.rootLock()
	if err != nil {
		t.Fatal(err)
	}
	if err = saveRegistration(reg, record); err != nil {
		regLock.Close()
		reg.Close()
		t.Fatal(err)
	}
	regLock.Close()
	reg.Close()
	if _, err = e2.Recover(t.Context(), "task", false); failureCode(t, err) != "quarantine-changed" {
		t.Fatalf("expected quarantine-changed from Recover, got %v", err)
	}
	if _, err = e2.Destroy(t.Context(), "task", true, false); err != nil {
		t.Fatalf("Destroy --force must discard stuck deleting lane: %v", err)
	}
	if _, err = os.Lstat(record.Quarantine); !os.IsNotExist(err) {
		t.Fatalf("quarantine still exists: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(cacheDir, "keep.txt")); err != nil || string(body) != "shared" {
		t.Fatalf("shared cache was modified: %q %v", body, err)
	}
}
