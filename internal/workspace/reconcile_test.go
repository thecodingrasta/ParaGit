package workspace

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestSyncCombinesIndependentEdits(t *testing.T) {
	r, e, lane := fixtureLane(t)
	os.WriteFile(filepath.Join(lane, "a.txt"), []byte("LOCAL\nsecond\nthird\nfourth\nfifth\n"), 0644)
	r.Write("a.txt", "first\nsecond\nthird\nfourth\nUPSTREAM\n")
	r.Commit("upstream")
	report, err := e.Sync(context.Background(), "task", false)
	if err != nil || len(report.Conflicts) != 0 {
		t.Fatal(report, err)
	}
	b, _ := os.ReadFile(filepath.Join(lane, "a.txt"))
	if string(b) != "LOCAL\nsecond\nthird\nfourth\nUPSTREAM\n" {
		t.Fatal("lost edit", string(b))
	}
}
func TestResolutionRetainsContributionAndOtherConflicts(t *testing.T) {
	r, e, lane := fixtureLane(t)
	for _, name := range []string{"a.txt", "b.txt"} {
		os.WriteFile(filepath.Join(lane, name), []byte("local\n"), 0644)
		r.Write(name, "upstream\n")
	}
	r.Commit("conflicting upstream")
	result, err := e.Sync(context.Background(), "task", false)
	if err != nil || len(result.Conflicts) != 2 {
		t.Fatal(result, err)
	}
	conflict := result.Conflicts[0]
	_, err = e.Resolve(context.Background(), "task", conflict.Path, ResolveOptions{UseLocal: true, ExpectedConflict: conflict.ID}, false)
	if err != nil {
		t.Fatal(err)
	}
	report, err := e.Status(context.Background(), "task")
	if err != nil || len(report.Conflicts) != 1 || len(report.Changes) != 2 {
		t.Fatal(report, err)
	}
	if _, err = e.Destroy(context.Background(), "task", false, false); err == nil {
		t.Fatal("resolved contribution became disposable")
	}
	remaining := report.Conflicts[0]
	_, err = e.Resolve(context.Background(), "task", remaining.Path, ResolveOptions{UseLocal: true, ExpectedConflict: remaining.ID}, false)
	if err != nil {
		t.Fatal(err)
	}
	status, err := e.Status(context.Background(), "task")
	if err != nil || len(status.Conflicts) != 0 || len(status.Changes) != 2 {
		t.Fatal(status, err)
	}
}
func TestUpstreamDeleteResolutionDoesNotTruncateOnFailure(t *testing.T) {
	r, e, lane := fixtureLane(t)
	os.WriteFile(filepath.Join(lane, "b.txt"), []byte("valuable local\n"), 0644)
	os.Remove(filepath.Join(r.Path, "b.txt"))
	r.Commit("delete")
	synced, err := e.Sync(context.Background(), "task", false)
	if err != nil || len(synced.Conflicts) != 1 {
		t.Fatal(synced, err)
	}
	conflict := synced.Conflicts[0]
	if _, err = e.Resolve(context.Background(), "task", "b.txt", ResolveOptions{UseUpstream: true, ExpectedConflict: "stale"}, false); err == nil {
		t.Fatal("accepted stale token")
	}
	b, _ := os.ReadFile(filepath.Join(lane, "b.txt"))
	if string(b) != "valuable local\n" {
		t.Fatal("truncated local file")
	}
	if _, err = e.Resolve(context.Background(), "task", "b.txt", ResolveOptions{UseUpstream: true, ExpectedConflict: conflict.ID}, false); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(lane, "b.txt")); !os.IsNotExist(err) {
		t.Fatal("upstream deletion not applied")
	}
}
func TestSyncDryRunLeavesSourceAndMetadataUnchanged(t *testing.T) {
	r, e, lane := fixtureLane(t)
	r.Write("b.txt", "upstream\n")
	r.Commit("upstream")
	before, _ := os.ReadFile(filepath.Join(lane, ".paragit", "manifest.json"))
	if _, err := e.Sync(context.Background(), "task", true); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(lane, ".paragit", "manifest.json"))
	b, _ := os.ReadFile(filepath.Join(lane, "b.txt"))
	if string(before) != string(after) || string(b) != "base\n" {
		t.Fatal("dry-run mutated lane")
	}
}

func TestResolveBlocksMetadataFromLaneFileAndHandlesMissingLocalAndMode(t *testing.T) {
	r, e, lane := fixtureLane(t)
	r.Write("b.txt", "upstream-exec\n")
	if err := os.Chmod(filepath.Join(r.Path, "b.txt"), 0755); err != nil {
		t.Fatal(err)
	}
	r.Git("update-index", "--add", "--chmod=+x", "b.txt")
	r.Commit("upstream exec")
	if err := os.WriteFile(filepath.Join(lane, "b.txt"), []byte("local-exec\n"), 0644); err != nil {
		t.Fatal(err)
	}
	synced, err := e.Sync(t.Context(), "task", false)
	if err != nil || len(synced.Conflicts) != 1 {
		t.Fatalf("expected 1 conflict: %+v %v", synced, err)
	}
	cid := synced.Conflicts[0].ID

	// 1. FromLaneFile must reject internal .paragit metadata paths.
	if _, err = e.Resolve(t.Context(), "task", "b.txt", ResolveOptions{
		ExpectedConflict: cid,
		FromFile:         ".paragit/manifest.json",
		FromLaneFile:     true,
	}, false); err == nil {
		t.Fatal("FromLaneFile accepted .paragit/manifest.json")
	}

	// 2. Delete conflicted file on disk; must be resolvable via --expect-local missing,
	// and --from-file must preserve upstream 0755 executable mode!
	if err = os.Remove(filepath.Join(lane, "b.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err = e.Resolve(t.Context(), "task", "b.txt", ResolveOptions{
		ExpectedConflict: cid,
		UseUpstream:      true,
	}, false); failureCode(t, err) != "local-content-changed" {
		t.Fatalf("expected local-content-changed when missing file not acknowledged, got: %v", err)
	}
	extFile := filepath.Join(t.TempDir(), "res.sh")
	if err = os.WriteFile(extFile, []byte("#!/bin/sh\necho ok\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = e.Resolve(t.Context(), "task", "b.txt", ResolveOptions{
		ExpectedConflict: cid,
		ExpectedLocal:    "missing",
		FromFile:         extFile,
	}, false); err != nil {
		t.Fatalf("resolve missing local with --expect-local missing failed: %v", err)
	}
	if runtime.GOOS != "windows" {
		if info, statErr := os.Stat(filepath.Join(lane, "b.txt")); statErr != nil || info.Mode().Perm()&0111 == 0 {
			t.Fatalf("lost upstream executable mode on resolved deleted file: %v %v", info, statErr)
		}
	}
	opened, err := e.openLane(t.Context(), "task")
	if err != nil {
		t.Fatal(err)
	}
	defer opened.close()
	review, err := e.Merge(t.Context(), "task", MergeOptions{}, false)
	if err != nil || review.Review == nil || review.Review.Files["b.txt"].Mode != 0755 {
		t.Fatalf("expected resolved mode 0755 in review, got: %+v %v", review.Review, err)
	}
}
