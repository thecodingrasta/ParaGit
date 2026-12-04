package workspace

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"paragit/internal/testutil"
)

func TestSyncAppliesUpstreamModeWithoutChangingBlob(t *testing.T) {
	r, e, lane := fixtureLane(t)
	original := r.Git("rev-parse", "HEAD:b.txt")
	r.Git("update-index", "--chmod=+x", "b.txt")
	r.Git("commit", "-m", "make b executable")
	if r.Git("rev-parse", "HEAD:b.txt") != original {
		t.Fatal("fixture changed the blob")
	}
	report, err := e.Sync(t.Context(), "task", false)
	if err != nil || report.ExitCode != 0 || len(report.Changes) != 0 {
		t.Fatalf("sync: %+v, %v", report, err)
	}
	opened, err := e.openLane(t.Context(), "task")
	if err != nil {
		t.Fatal(err)
	}
	defer opened.close()
	if got := opened.snapshot.Baseline.Files["b.txt"].Mode; got != 0755 {
		t.Fatalf("baseline mode = %o, want 0755", got)
	}
	if runtime.GOOS != "windows" && opened.snapshot.Manifest.RespectExecutableBits {
		info, err := os.Stat(filepath.Join(lane, "b.txt"))
		if err != nil || info.Mode().Perm()&0111 == 0 {
			t.Fatalf("lane executable mode was not applied: %v, %v", info, err)
		}
	}
}

func TestSyncAppliesAttributeOnlyCheckoutChange(t *testing.T) {
	r := testutil.NewRepository(t)
	r.Write(".gitattributes", "*.txt text eol=lf\n")
	r.Write("clean.txt", "one\ntwo\n")
	r.Write("dirty.txt", "one\ntwo\n")
	r.Commit("LF baseline")
	original := r.Git("rev-parse", "HEAD:clean.txt")
	e, err := New(t.Context(), r.Path, filepath.Join(r.Parent, "lanes"))
	if err != nil {
		t.Fatal(err)
	}
	created, err := e.Create(t.Context(), "task", CreateOptions{All: true, AllowTempRoot: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	lane := created.Workspace.Path
	writeLane(t, lane, "dirty.txt", "my edit\ntwo\n")
	r.Write(".gitattributes", "*.txt text eol=crlf\n")
	r.Commit("CRLF checkout")
	if r.Git("rev-parse", "HEAD:clean.txt") != original {
		t.Fatal("fixture changed the blob")
	}
	report, err := e.Sync(t.Context(), "task", false)
	if err != nil || len(report.Changes) != 1 || report.Changes[0].Path != "dirty.txt" {
		t.Fatalf("sync: %+v, %v", report, err)
	}
	if got := string(readLane(t, lane, "clean.txt")); got != "one\r\ntwo\r\n" {
		t.Fatalf("clean checkout = %q", got)
	}
	if got := string(readLane(t, lane, "dirty.txt")); got != "my edit\ntwo\n" {
		t.Fatalf("local checkout bytes changed: %q", got)
	}
	opened, err := e.openLane(t.Context(), "task")
	if err != nil {
		t.Fatal(err)
	}
	defer opened.close()
	for _, name := range []string{"clean.txt", "dirty.txt"} {
		if got := opened.snapshot.Baseline.Files[name].Eol; got != "crlf" {
			t.Fatalf("%s baseline eol = %q", name, got)
		}
	}
}

func TestSyncRequiresResolutionForEditedFileWhenNormalizationChanges(t *testing.T) {
	for _, tc := range []struct {
		name, want string
	}{
		{"local", "my edit\r\ntwo\r\n"},
		{"upstream", "one\ntwo\n"},
		{"from-file", "my edit\ntwo\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testutil.NewRepository(t)
			r.Write(".gitattributes", "*.txt text eol=crlf\n")
			r.Write("notes.txt", "one\ntwo\n")
			r.Commit("CRLF baseline")
			e, err := New(t.Context(), r.Path, filepath.Join(r.Parent, "lanes"))
			if err != nil {
				t.Fatal(err)
			}
			created, err := e.Create(t.Context(), "task", CreateOptions{All: true, AllowTempRoot: true}, false)
			if err != nil {
				t.Fatal(err)
			}
			lane := created.Workspace.Path
			local := "my edit\r\ntwo\r\n"
			writeLane(t, lane, "notes.txt", local)
			r.Write(".gitattributes", "*.txt -text\n")
			r.Commit("compare raw bytes")
			report, err := e.Sync(t.Context(), "task", false)
			if err != nil || report.ExitCode != 1 || len(report.Conflicts) != 1 || report.Conflicts[0].Path != "notes.txt" {
				t.Fatalf("expected one conflict: %+v, %v", report, err)
			}
			if got := string(readLane(t, lane, "notes.txt")); got != local {
				t.Fatalf("local bytes changed: %q", got)
			}
			options := ResolveOptions{ExpectedConflict: report.Conflicts[0].ID}
			switch tc.name {
			case "local":
				options.UseLocal = true
			case "upstream":
				options.UseUpstream = true
			case "from-file":
				options.FromFile = filepath.Join(t.TempDir(), "resolution.txt")
				if err := os.WriteFile(options.FromFile, []byte(tc.want), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := e.Resolve(t.Context(), "task", "notes.txt", options, false); err != nil {
				t.Fatal(err)
			}
			if got := string(readLane(t, lane, "notes.txt")); got != tc.want {
				t.Fatalf("resolved bytes = %q, want %q", got, tc.want)
			}
			status, err := e.Status(t.Context(), "task")
			if err != nil || len(status.Conflicts) != 0 {
				t.Fatalf("resolution not accepted: %+v, %v", status, err)
			}
			if options.UseUpstream {
				if len(status.Changes) != 0 {
					t.Fatalf("expected clean lane: %+v", status)
				}
				return
			}
			review, err := e.Merge(t.Context(), "task", MergeOptions{}, false)
			if err != nil || review.Review == nil {
				t.Fatalf("prepare: %+v, %v", review, err)
			}
			approved, err := e.Merge(t.Context(), "task", MergeOptions{Commit: true, Approve: true, ReviewID: review.Review.ID, Message: "keep resolved bytes"}, false)
			if err != nil || approved.Review == nil {
				t.Fatalf("commit: %+v, %v", approved, err)
			}
			body, err := e.Repository.Run(t.Context(), r.Path, nil, "cat-file", "blob", approved.Review.Commit+":notes.txt")
			if err != nil || string(body) != tc.want {
				t.Fatalf("reviewed Git blob = %q, %v; want %q", body, err, tc.want)
			}
		})
	}
}

func TestSyncReclassifiesBinaryWhenForcedTextBecomesAuto(t *testing.T) {
	r := testutil.NewRepository(t)
	r.Write(".gitattributes", "asset.dat text eol=crlf\n")
	r.Write("asset.dat", "binary\x00\n")
	r.Commit("forced text")
	blob := r.Git("rev-parse", "HEAD:asset.dat")
	e, err := New(t.Context(), r.Path, filepath.Join(r.Parent, "lanes"))
	if err != nil {
		t.Fatal(err)
	}
	created, err := e.Create(t.Context(), "task", CreateOptions{All: true, AllowTempRoot: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(readLane(t, created.Workspace.Path, "asset.dat")); got != "binary\x00\r\n" {
		t.Fatalf("forced text = %q", got)
	}
	r.Write(".gitattributes", "asset.dat text=auto eol=crlf\n")
	r.Commit("classify committed bytes")
	if r.Git("rev-parse", "HEAD:asset.dat") != blob {
		t.Fatal("fixture changed the blob")
	}
	if report, err := e.Sync(t.Context(), "task", false); err != nil || len(report.Changes) != 0 {
		t.Fatalf("sync: %+v, %v", report, err)
	}
	if got := string(readLane(t, created.Workspace.Path, "asset.dat")); got != "binary\x00\n" {
		t.Fatalf("automatic binary checkout = %q", got)
	}
}

func TestSyncReportsAddConflictAcrossNormalizationPolicies(t *testing.T) {
	r := testutil.NewRepository(t)
	r.Write(".gitattributes", "*.txt text eol=crlf\n")
	r.Write("base.txt", "baseline\n")
	r.Commit("text checkout")
	e, err := New(t.Context(), r.Path, filepath.Join(r.Parent, "lanes"))
	if err != nil {
		t.Fatal(err)
	}
	created, err := e.Create(t.Context(), "task", CreateOptions{All: true, AllowTempRoot: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	writeLane(t, created.Workspace.Path, "new.txt", "same text\r\n")
	r.Write(".gitattributes", "*.txt -text\n")
	r.Write("new.txt", "same text\n")
	r.Commit("raw upstream file")
	report, err := e.Sync(t.Context(), "task", false)
	if err != nil || report.ExitCode != 1 || len(report.Conflicts) != 1 || report.Conflicts[0].Path != "new.txt" {
		t.Fatalf("expected add conflict: %+v, %v", report, err)
	}
	if got := string(readLane(t, created.Workspace.Path, "new.txt")); got != "same text\r\n" {
		t.Fatalf("conflicting lane bytes changed: %q", got)
	}
}

func TestSyncReclassifiesAutoWhenRepositoryInfoOverrideIsRemoved(t *testing.T) {
	r := testutil.NewRepository(t)
	r.Write(".gitattributes", "asset.dat text=auto eol=crlf\n")
	r.Write(".git/info/attributes", "asset.dat text eol=crlf\n")
	r.Write("asset.dat", "binary\x00\n")
	r.Commit("automatic binary policy and local override")
	e, err := New(t.Context(), r.Path, filepath.Join(r.Parent, "lanes"))
	if err != nil {
		t.Fatal(err)
	}
	created, err := e.Create(t.Context(), "task", CreateOptions{All: true, AllowTempRoot: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	lane := created.Workspace.Path
	if got := string(readLane(t, lane, "asset.dat")); got != "binary\x00\r\n" {
		t.Fatalf("fixture forced-text checkout = %q", got)
	}
	if err := os.Remove(filepath.Join(r.Path, ".git", "info", "attributes")); err != nil {
		t.Fatal(err)
	}
	r.Write("unrelated.txt", "advance branch\n")
	r.Commit("advance without touching asset or attributes")
	if report, err := e.Sync(t.Context(), "task", false); err != nil || len(report.Changes) != 0 {
		t.Fatalf("sync: %+v, %v", report, err)
	}
	if got := string(readLane(t, lane, "asset.dat")); got != "binary\x00\n" {
		t.Fatalf("automatic binary checkout = %q", got)
	}
}
