package workspace

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWorktreeFreeReviewDoesNotNeedRegistryLock(t *testing.T) {
	_, e, folder := fixtureLane(t)
	if err := os.WriteFile(filepath.Join(folder, "a.txt"), []byte("reviewed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	registry, rootLock, err := e.rootLock()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	defer rootLock.Close()
	report, err := e.Merge(t.Context(), "task", MergeOptions{}, false)
	if err != nil || report.Review == nil || report.Review.State != "prepared" || report.Review.Path != "" {
		t.Fatalf("independent review: %+v, %v", report, err)
	}
	if _, err = e.Merge(t.Context(), "task", MergeOptions{Worktree: true}, false); failureCode(t, err) != "workspace-busy" {
		t.Fatalf("explicit worktree must take registry lock: %v", err)
	}
	opened, err := e.openLane(t.Context(), "task")
	if err != nil {
		t.Fatal(err)
	}
	defer opened.close()
	lock, err := opened.store.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err = e.Merge(t.Context(), "task", MergeOptions{}, false); failureCode(t, err) != "workspace-busy" {
		t.Fatalf("review must respect same-lane exclusion: %v", err)
	}
}

func TestStatusInventoriesMappedLaneOnceAndReportsNewInputs(t *testing.T) {
	e, _, cache := sharingFixture(t)
	created, err := e.Create(t.Context(), "scoped", CreateOptions{AllowTempRoot: true, Projects: []string{"A"}}, false)
	if err != nil {
		t.Fatal(err)
	}
	folder := created.Workspace.Path
	if _, err := e.Share(t.Context(), "scoped", "packages", cache, "fixture", true, false); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(folder, "outside")
	if err := os.Mkdir(outside, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "packages.config"), []byte("<packages/>\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		directory := t.TempDir()
		trace := filepath.Join(directory, "inventories")
		wrapper := filepath.Join(directory, "git")
		t.Setenv("WC_TEST_GIT", e.Repository.Executable)
		t.Setenv("WC_TEST_TRACE", trace)
		if err := os.WriteFile(wrapper, []byte(`#!/bin/sh
for argument do
	if [ "$argument" = ls-files ]; then
		printf 'inventory\n' >> "$WC_TEST_TRACE"
		break
	fi
done
exec "$WC_TEST_GIT" "$@"
`), 0700); err != nil {
			t.Fatal(err)
		}
		e.Repository.Executable = wrapper
		t.Cleanup(func() {
			body, err := os.ReadFile(trace)
			if err != nil || string(body) != "inventory\n" {
				t.Errorf("expected one Git candidate inventory, got %q, %v", body, err)
			}
		})
	}
	report, err := e.Status(t.Context(), "scoped")
	if err != nil || len(report.Changes) != 0 || !strings.Contains(strings.Join(report.Warnings, "\n"), "outside/packages.config") {
		t.Fatalf("new dependency input not reported: %+v, %v", report, err)
	}
}

func TestStatusHashesSameSizeRawEditsWithRestoredTimestamp(t *testing.T) {
	repo, e, folder := fixtureLane(t)
	payload := strings.Repeat("raw\r\n", 256<<10)
	repo.Write(".gitattributes", "payload.dat -text\n")
	repo.Write("payload.dat", payload)
	repo.Commit("raw payload")
	if _, err := e.Sync(t.Context(), "task", false); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(folder, "payload.dat")
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(name, []byte("x"+payload[1:]), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(name, time.Now(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	report, err := e.Status(t.Context(), "task")
	if err != nil || len(report.Changes) != 1 || report.Changes[0].Path != "payload.dat" || report.Changes[0].Kind != "modified" {
		t.Fatalf("same-size raw edit: %+v, %v", report, err)
	}
}

func TestPrepareReviewRefusesReplacementAndLockedLane(t *testing.T) {
	_, e, _ := fixtureLane(t)
	synced, err := e.Sync(t.Context(), "task", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.Destroy(t.Context(), "task", false, false); err != nil {
		t.Fatal(err)
	}
	replacement, err := e.Create(t.Context(), "task", CreateOptions{All: true, AllowTempRoot: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.prepareReview(t.Context(), "task", synced.Workspace.ID, false); failureCode(t, err) != "ownership-mismatch" {
		t.Fatalf("review should refuse replacement lane: %v", err)
	}
	opened, err := e.openLane(t.Context(), "task")
	if err != nil {
		t.Fatal(err)
	}
	defer opened.close()
	lock, err := opened.store.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err = e.prepareReview(t.Context(), "task", replacement.Workspace.ID, false); failureCode(t, err) != "workspace-busy" {
		t.Fatalf("preparation must independently take the lane lock: %v", err)
	}
}

func TestPrepareReviewRefusesNewConflicts(t *testing.T) {
	repo, e, folder := fixtureLane(t)
	synced, err := e.Sync(t.Context(), "task", false)
	if err != nil {
		t.Fatal(err)
	}
	repo.Write("b.txt", "upstream\n")
	repo.Commit("advance upstream")
	if err := os.WriteFile(filepath.Join(folder, "b.txt"), []byte("local\n"), 0600); err != nil {
		t.Fatal(err)
	}
	peer, err := e.Sync(t.Context(), "task", false)
	if err != nil || len(peer.Conflicts) != 1 {
		t.Fatalf("peer did not record conflict: %+v, %v", peer, err)
	}
	report, err := e.prepareReview(t.Context(), "task", synced.Workspace.ID, false)
	if err != nil || report.ExitCode != 1 || len(report.Conflicts) != 1 || report.Review != nil {
		t.Fatalf("conflict must block preparation: %+v, %v", report, err)
	}
}

func TestReloadLockedRejectsReplacedDirectoryWithSameManifest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows native root handle prevents renaming its directory")
	}
	_, e, folder := fixtureLane(t)
	opened, err := e.openLane(t.Context(), "task")
	if err != nil {
		t.Fatal(err)
	}
	defer opened.close()
	retired := folder + "-retired"
	if err = os.Rename(folder, retired); err != nil {
		t.Fatal(err)
	}
	if err = os.CopyFS(folder, os.DirFS(retired)); err != nil {
		t.Fatal(err)
	}
	lock, err := e.reloadLocked(t.Context(), opened)
	if lock != nil {
		lock.Close()
	}
	if failureCode(t, err) != "ownership-mismatch" {
		t.Fatalf("lock on old physical directory cannot authorize same-ID replacement: %v", err)
	}
}

func TestPrepareReviewPreservesRootScopeChecks(t *testing.T) {
	_, e, _ := fixtureLane(t)
	synced, err := e.Sync(t.Context(), "task", false)
	if err != nil {
		t.Fatal(err)
	}
	coordination := filepath.Join(e.WorkRoot, filepath.FromSlash(coordinationFile))
	if err = os.WriteFile(coordination, []byte("other protocol\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = e.prepareReview(t.Context(), "task", synced.Workspace.ID, false); failureCode(t, err) != "incompatible-root-coordination" {
		t.Fatalf("prepare must check root protocol: %v", err)
	}
	if err = os.WriteFile(coordination, []byte(coordinationRecord()), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(filepath.Join(e.WorkRoot, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = e.prepareReview(t.Context(), "task", synced.Workspace.ID, false); err == nil {
		t.Fatal("prepare must refuse a lane root inside a Git checkout")
	}
}

func TestConcurrentRootCoordinationInitializationIsRaceFree(t *testing.T) {
	for round := 0; round < 15; round++ {
		e := &Engine{WorkRoot: filepath.Join(t.TempDir(), "lanes")}
		if err := os.MkdirAll(e.WorkRoot, 0700); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		errs := make(chan error, 16)
		for g := 0; g < 16; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := e.checkMutationCoordination(); err != nil {
					errs <- err
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("round %d concurrent checkMutationCoordination failed: %v", round, err)
		}
		coord := filepath.Join(e.WorkRoot, filepath.FromSlash(coordinationFile))
		if body, err := os.ReadFile(coord); err != nil || string(body) != coordinationRecord() {
			t.Fatalf("round %d coordination record = %q, %v", round, body, err)
		}
	}
}
