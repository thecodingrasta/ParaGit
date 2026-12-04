package state

import (
	"encoding/json"
	"os"
	"paragit/internal/eol"
	"paragit/internal/fsops"
	"paragit/internal/model"
	"path/filepath"
	"testing"
)

func fixture(t *testing.T) (*Store, *fsops.Root, model.Snapshot) {
	t.Helper()
	root, err := fsops.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	s := New(root)
	snapshot := model.Snapshot{Manifest: model.Manifest{SchemaVersion: 1, ID: "0123456789abcdef0123456789abcdef", Generation: 1, Phase: "ready"}, Baseline: model.Baseline{Files: map[string]model.FileVersion{}}, Conflicts: []model.Conflict{}}
	if err = s.Save(snapshot); err != nil {
		t.Fatal(err)
	}
	return s, root, snapshot
}

func TestRecoveryRequiresMaterializedLineEndings(t *testing.T) {
	store, root, next := fixture(t)
	next.Manifest.Generation++
	tx, err := store.Begin(next)
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("one\ntwo\n")
	after := model.Version(model.Regular, 0644, canonical)
	after.Eol = eol.CRLF
	if err = tx.Add("file", model.FileVersion{}, after, canonical, false); err != nil {
		t.Fatal(err)
	}
	if err = tx.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = root.WriteAtomic("file", canonical, 0644); err != nil {
		t.Fatal(err)
	}
	if err = store.Recover(t.Context()); err == nil {
		t.Fatal("an external LF write was accepted as the transaction's CRLF output")
	}
	body, err := root.ReadFile("file")
	if err != nil || string(body) != string(canonical) {
		t.Fatalf("external change was not preserved: %q, %v", body, err)
	}
	if err = root.WriteAtomic("file", eol.ToLane(canonical, after.Eol), 0644); err != nil {
		t.Fatal(err)
	}
	if err = store.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryAfterSnapshotCommitPreservesLaterDeletion(t *testing.T) {
	store, root, next := fixture(t)
	next.Manifest.Generation++
	tx, err := store.Begin(next)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("created")
	if err = tx.Add("file", model.FileVersion{}, model.Version(model.Regular, 0644, body), body, false); err != nil {
		t.Fatal(err)
	}
	if err = tx.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = root.WriteAtomic("file", body, 0644); err != nil {
		t.Fatal(err)
	}
	// The process stopped after committing the snapshot but before removing
	// the journal. The owner subsequently removed a file from the lane.
	if err = store.Save(next); err != nil {
		t.Fatal(err)
	}
	if err = root.Remove("file"); err != nil {
		t.Fatal(err)
	}
	if err = store.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"file", JournalPath} {
		if _, err = root.Lstat(name); !os.IsNotExist(err) {
			t.Fatalf("%s remains after committed recovery: %v", name, err)
		}
	}
}

func TestRecoveryRefusesDifferentSnapshotAtCommittedGeneration(t *testing.T) {
	store, root, next := fixture(t)
	next.Manifest.Generation++
	tx, err := store.Begin(next)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	other := next
	other.Manifest.Branch = "refs/heads/other"
	if err = store.Save(other); err != nil {
		t.Fatal(err)
	}
	if err = store.Recover(t.Context()); err == nil {
		t.Fatal("recovery accepted different metadata at the journalled generation")
	}
	if _, err = root.Lstat(JournalPath); err != nil {
		t.Fatalf("mismatched snapshot lost its journal: %v", err)
	}
}

func TestRecoveryPreservesLineEndingOnlyEditToExistingFile(t *testing.T) {
	store, root, next := fixture(t)
	next.Manifest.Generation++
	before := model.Version(model.Regular, 0644, []byte("old\n"))
	after := model.Version(model.Regular, 0644, []byte("new\n"))
	before.Eol, after.Eol = eol.CRLF, eol.CRLF
	if err := root.WriteAtomic("file", []byte("old\r\n"), 0644); err != nil {
		t.Fatal(err)
	}
	tx, err := store.Begin(next)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Add("file", before, after, []byte("new\n"), false); err != nil {
		t.Fatal(err)
	}
	if err = tx.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = root.WriteAtomic("file", []byte("old\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = store.Recover(t.Context()); err == nil {
		t.Fatal("recovery accepted an external line-ending-only edit as its planned before state")
	}
	if got, err := root.ReadFile("file"); err != nil || string(got) != "old\n" {
		t.Fatalf("the external edit was changed: %q, %v", got, err)
	}
}

func TestInterruptedObjectStagingDoesNotBlockLaterTransaction(t *testing.T) {
	store, root, next := fixture(t)
	next.Manifest.Generation++
	old := ".paragit/objects/" + fsops.TempPrefix + "0123456789abcdef0123456789abcdef"
	owned := objectStaging + "/" + model.Hash([]byte("partly staged object"))
	for _, name := range []string{old, owned} {
		if err := root.WriteAtomic(name, []byte("partial"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := store.Begin(next)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = tx.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}
	if body, err := root.ReadFile(old); err != nil || string(body) != "partial" {
		t.Fatalf("legacy unproven data was overwritten or removed: %q %v", body, err)
	}
	if _, err = root.Lstat(owned); !os.IsNotExist(err) {
		t.Fatalf("abandoned owned blob staging was not collected: %v", err)
	}
}
func TestRecoveryReplaysPartialTransaction(t *testing.T) {
	s, root, next := fixture(t)
	next.Manifest.Generation++
	tx, err := s.Begin(next)
	if err != nil {
		t.Fatal(err)
	}
	after := model.Version(model.Regular, 0644, []byte("new"))
	for _, name := range []string{"a", "b"} {
		if err = tx.Add(name, model.FileVersion{}, after, []byte("new"), false); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = root.WriteAtomic("a", []byte("new"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = s.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		b, err := root.ReadFile(name)
		if err != nil || string(b) != "new" {
			t.Fatal(name, string(b), err)
		}
	}
	loaded, err := s.Load()
	if err != nil || loaded.Manifest.Generation != 2 {
		t.Fatal(loaded, err)
	}
}
func TestRecoveryPreservesLaterEdits(t *testing.T) {
	s, root, next := fixture(t)
	next.Manifest.Generation++
	tx, _ := s.Begin(next)
	after := model.Version(model.Regular, 0644, []byte("proposed"))
	tx.Add("a", model.FileVersion{}, after, []byte("proposed"), false)
	tx.Prepare(t.Context())
	root.WriteAtomic("a", []byte("new user edit"), 0644)
	if err := s.Recover(t.Context()); err == nil {
		t.Fatal("overwrote newer edit")
	}
	b, _ := root.ReadFile("a")
	if string(b) != "new user edit" {
		t.Fatal(string(b))
	}
	if _, err := root.Lstat(JournalPath); os.IsNotExist(err) {
		t.Fatal("lost recovery journal")
	}
}
func TestOnlyOneWriterCanHoldLaneLock(t *testing.T) {
	s, _, _ := fixture(t)
	first, err := s.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := s.Lock()
	if err == nil {
		second.Close()
		t.Fatal("second writer acquired lock")
	}
}

func TestRejectsCorruptFileKinds(t *testing.T) {
	s, root, snapshot := fixture(t)
	snapshot.Baseline.Files["valuable"] = model.FileVersion{Kind: "corrupt"}
	body, _ := json.Marshal(snapshot)
	if err := root.WriteAtomic(ManifestPath, body, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(); err == nil {
		t.Fatal("unknown file kind treated as missing")
	}
}

func TestRejectsJournalIdentityReplacement(t *testing.T) {
	s, root, snapshot := fixture(t)
	if err := s.Save(snapshot); err != nil {
		t.Fatal(err)
	}
	next := snapshot
	next.Manifest.Generation++
	next.Manifest.ID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	journal := Journal{SchemaVersion: 1, WorkspaceID: snapshot.Manifest.ID, FromGeneration: 1, Next: next}
	body, _ := json.Marshal(journal)
	root.WriteAtomic(JournalPath, body, 0600)
	if err := s.Recover(t.Context()); err == nil {
		t.Fatal("journal replaced the owned workspace identity")
	}
	loaded, _ := s.Load()
	if loaded.Manifest.ID != snapshot.Manifest.ID {
		t.Fatal("identity changed")
	}
}

func TestWindowsJunctionIsALinkCandidateButOtherSpecialFilesAreNot(t *testing.T) {
	cases := []struct {
		mode     os.FileMode
		platform string
		want     bool
	}{
		{os.ModeSymlink, "linux", true}, {os.ModeSymlink, "windows", true},
		{os.ModeIrregular, "windows", true}, {os.ModeIrregular, "linux", false},
		{os.ModeDir, "windows", false}, {os.ModeNamedPipe, "windows", false}, {0600, "windows", false},
	}
	for _, c := range cases {
		if got := linkCandidate(c.mode, c.platform); got != c.want {
			t.Errorf("mode=%s platform=%s: got %v, want %v", c.mode, c.platform, got, c.want)
		}
	}
}

func TestRecoveryFinishesDirectoryReplacementAfterPartialDeletion(t *testing.T) {
	store, root, next := fixture(t)
	old := model.Version(model.Regular, 0644, []byte("old"))
	after := model.Version(model.Regular, 0644, []byte("replacement"))
	if err := root.WriteAtomic("shape/nested/old.txt", []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}
	next.Manifest.Generation++
	next.Baseline.Files["shape"] = after
	tx, err := store.Begin(next)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Add("shape", model.FileVersion{}, after, []byte("replacement"), false); err != nil {
		t.Fatal(err)
	}
	if err = tx.Add("shape/nested/old.txt", old, model.FileVersion{}, nil, false); err != nil {
		t.Fatal(err)
	}
	if err = tx.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = root.Remove("shape/nested/old.txt"); err != nil {
		t.Fatal(err)
	}
	if err = store.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	body, err := root.ReadFile("shape")
	if err != nil || string(body) != "replacement" {
		t.Fatal(string(body), err)
	}
}
func TestTransactionRefusesUnplannedParentReplacement(t *testing.T) {
	store, root, next := fixture(t)
	if err := root.WriteAtomic("parent", []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}
	next.Manifest.Generation++
	tx, err := store.Begin(next)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("new")
	if err = tx.Add("parent/child", model.FileVersion{}, model.Version(model.Regular, 0644, body), body, false); err != nil {
		t.Fatal(err)
	}
	if err = tx.Prepare(t.Context()); err == nil {
		t.Fatal("prepared a child write through an unplanned parent file")
	}
	if body, err = root.ReadFile("parent"); err != nil || string(body) != "keep" {
		t.Fatal("parent changed")
	}
}

func TestStagedOperationVerifiesContentBeforePreparingJournal(t *testing.T) {
	store, root, next := fixture(t)
	next.Manifest.Generation++
	body := []byte("staged contribution")
	after := model.Version(model.Regular, 0644, body)
	tx, err := store.Begin(next)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.AddStaged("source", model.FileVersion{}, after, false); err != nil {
		t.Fatal(err)
	}
	if err = tx.Prepare(t.Context()); err == nil {
		t.Fatal("prepared without staged content")
	}
	if _, err = root.Lstat(JournalPath); !os.IsNotExist(err) {
		t.Fatal("invalid staged input created a journal")
	}
	if _, err = store.PutBlob(body); err != nil {
		t.Fatal(err)
	}
	if err = tx.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = tx.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}
	actual, err := root.ReadFile("source")
	if err != nil || string(actual) != string(body) {
		t.Fatal(string(actual), err)
	}
}

func TestRecoverPreparedCheckoutOnlyChange(t *testing.T) {
	for _, tc := range []struct {
		name, physical string
	}{
		{"before-write", "one\ntwo\n"},
		{"after-write", "one\r\ntwo\r\n"},
		{"external-edit", "one\r\ntwo\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, root, next := fixture(t)
			next.Manifest.Generation++
			canonical := []byte("one\ntwo\n")
			before := model.Version(model.Regular, 0644, canonical)
			after := before
			before.Eol, after.Eol = eol.LF, eol.CRLF
			if err := root.WriteAtomic("file", canonical, 0644); err != nil {
				t.Fatal(err)
			}
			tx, err := store.Begin(next)
			if err != nil {
				t.Fatal(err)
			}
			if err := tx.Add("file", before, after, canonical, false); err != nil {
				t.Fatal(err)
			}
			if err := tx.Prepare(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := root.WriteAtomic("file", []byte(tc.physical), 0644); err != nil {
				t.Fatal(err)
			}
			err = store.Recover(t.Context())
			if tc.name == "external-edit" {
				if err == nil {
					t.Fatal("externally mixed line endings were overwritten")
				}
				if _, err := root.Lstat(JournalPath); err != nil {
					t.Fatalf("recovery journal lost: %v", err)
				}
				if body, err := root.ReadFile("file"); err != nil || string(body) != tc.physical {
					t.Fatalf("external edit = %q, %v", body, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if body, err := root.ReadFile("file"); err != nil || string(body) != "one\r\ntwo\r\n" {
				t.Fatalf("recovered checkout = %q, %v", body, err)
			}
			if _, err := root.Lstat(JournalPath); !os.IsNotExist(err) {
				t.Fatalf("expected recovery to clear journal: %v", err)
			}
		})
	}
}

func TestSymlinkToDirectoryAndDirectoryToSymlinkRecovery(t *testing.T) {
	store, root, snap := fixture(t)
	if err := root.ProbeSymlink(); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := root.WriteAtomic("target/hello.txt", []byte("hi"), 0644); err != nil {
		t.Fatal(err)
	}
	linkTarget := []byte("target")
	linkVer := model.Version(model.Symlink, 0120000, linkTarget)
	if err := root.ReplaceSymlink("pkg", string(linkTarget), false); err != nil {
		t.Fatal(err)
	}

	// 1. Symlink -> Directory transition (Prepare + Apply)
	next1 := snap
	next1.Manifest.Generation++
	tx1, err := store.Begin(next1)
	if err != nil {
		t.Fatal(err)
	}
	fileBody := []byte("package main\n")
	fileVer := model.Version(model.Regular, 0644, fileBody)
	if err = tx1.Add("pkg", linkVer, model.FileVersion{}, nil, false); err != nil {
		t.Fatal(err)
	}
	if err = tx1.Add("pkg/main.go", model.FileVersion{}, fileVer, fileBody, false); err != nil {
		t.Fatal(err)
	}
	if err = tx1.Prepare(t.Context()); err != nil {
		t.Fatalf("Prepare symlink->dir failed: %v", err)
	}
	if err = tx1.Apply(t.Context()); err != nil {
		t.Fatalf("Apply symlink->dir failed: %v", err)
	}

	// 2. Directory -> Symlink interrupted right before manifest save -> Recover
	next2 := next1
	next2.Manifest.Generation++
	tx2, err := store.Begin(next2)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx2.Add("pkg/main.go", fileVer, model.FileVersion{}, nil, false); err != nil {
		t.Fatal(err)
	}
	if err = tx2.Add("pkg", model.FileVersion{}, linkVer, linkTarget, false); err != nil {
		t.Fatal(err)
	}
	if err = tx2.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Simulate partial apply that deleted pkg/main.go, removed pkg/, and created symlink pkg,
	// crashing before saving the new manifest snapshot.
	if err = root.Remove("pkg/main.go"); err != nil {
		t.Fatal(err)
	}
	if err = root.Remove("pkg"); err != nil {
		t.Fatal(err)
	}
	if err = root.ReplaceSymlink("pkg", string(linkTarget), false); err != nil {
		t.Fatal(err)
	}
	if err = store.Recover(t.Context()); err != nil {
		t.Fatalf("Recover dir->symlink failed: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(root.Path, "pkg", "hello.txt")); err != nil || string(body) != "hi" {
		t.Fatalf("recovered symlink unreadable: %q %v", body, err)
	}
}

func TestTransactionWritesChainedAndSymlinkOnlyDirectoryLinks(t *testing.T) {
	store, root, next := fixture(t)
	if err := root.ProbeSymlink(); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	next.Manifest.Generation++
	tx, err := store.Begin(next)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("chained")
	if err = tx.Add("z_real/file.txt", model.FileVersion{}, model.Version(model.Regular, 0644, payload), payload, false); err != nil {
		t.Fatal(err)
	}
	// a_chain -> m_link -> z_real, and b_dir -> symonly (where symonly only contains a symlink!)
	for name, target := range map[string]string{
		"a_chain":      "m_link",
		"m_link":       "z_real",
		"b_dir":        "symonly",
		"symonly/leaf": "../z_real/file.txt",
	} {
		b := []byte(target)
		if err = tx.Add(name, model.FileVersion{}, model.Version(model.Symlink, 0120000, b), b, false); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = tx.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, check := range []string{
		filepath.Join(root.Path, "a_chain", "file.txt"),
		filepath.Join(root.Path, "b_dir", "leaf"),
	} {
		if got, err := os.ReadFile(check); err != nil || string(got) != "chained" {
			t.Fatalf("chained/symlink-only link %s unreadable: %q %v", check, got, err)
		}
	}
}

func TestJunctionToDirectoryAndDirectoryToJunctionRecovery(t *testing.T) {
	if fsops.DirectoryLinkStrategy != "junction" {
		t.Skip("Windows junction transition check")
	}
	store, root, snap := fixture(t)
	externalDir := filepath.Join(t.TempDir(), "external-target")
	if err := os.MkdirAll(externalDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(externalDir, "hello.txt"), []byte("junction-hi"), 0600); err != nil {
		t.Fatal(err)
	}
	linkVer := model.Version(model.Symlink, 0120000, []byte(externalDir))
	if err := root.ReplaceDirectoryLink("pkg", externalDir); err != nil {
		t.Fatal(err)
	}

	// 1. Junction -> Directory transition (Prepare + Apply)
	next1 := snap
	next1.Manifest.Generation++
	tx1, err := store.Begin(next1)
	if err != nil {
		t.Fatal(err)
	}
	fileBody := []byte("package main\n")
	fileVer := model.Version(model.Regular, 0644, fileBody)
	if err = tx1.Add("pkg", linkVer, model.FileVersion{}, nil, false); err != nil {
		t.Fatal(err)
	}
	if err = tx1.Add("pkg/main.go", model.FileVersion{}, fileVer, fileBody, false); err != nil {
		t.Fatal(err)
	}
	if err = tx1.Prepare(t.Context()); err != nil {
		t.Fatalf("Prepare junction->dir failed: %v", err)
	}
	if err = tx1.Apply(t.Context()); err != nil {
		t.Fatalf("Apply junction->dir failed: %v", err)
	}

	// 2. Directory -> Junction interrupted right before manifest save -> Recover
	next2 := next1
	next2.Manifest.Generation++
	next2.Manifest.Mappings = []model.Mapping{{Path: "pkg", Target: externalDir, Platform: "windows/amd64", DependencyIdentity: "test"}}
	tx2, err := store.Begin(next2)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx2.Add("pkg/main.go", fileVer, model.FileVersion{}, nil, false); err != nil {
		t.Fatal(err)
	}
	if err = tx2.Add("pkg", model.FileVersion{}, linkVer, []byte(externalDir), true); err != nil {
		t.Fatal(err)
	}
	if err = tx2.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = root.Remove("pkg/main.go"); err != nil {
		t.Fatal(err)
	}
	if err = root.Remove("pkg"); err != nil {
		t.Fatal(err)
	}
	if err = root.ReplaceDirectoryLink("pkg", externalDir); err != nil {
		t.Fatal(err)
	}
	if err = store.Recover(t.Context()); err != nil {
		t.Fatalf("Recover dir->junction failed: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(root.Path, "pkg", "hello.txt")); err != nil || string(body) != "junction-hi" {
		t.Fatalf("recovered junction unreadable: %q %v", body, err)
	}
}

func TestOrderLinkWavesOrdersChainedAndNestedLinks(t *testing.T) {
	links := []Operation{
		{Path: "a_chain"},
		{Path: "b_dir"},
		{Path: "m_link"},
		{Path: "symonly/leaf"},
	}
	targets := map[string]string{
		"a_chain":      "m_link",
		"b_dir":        "symonly",
		"m_link":       "z_real",
		"symonly/leaf": "../z_real/file.txt",
	}
	waves := OrderLinkWaves(links, func(op Operation) string { return op.Path }, func(op Operation) (string, bool) {
		target, ok := targets[op.Path]
		return target, ok
	})
	if len(waves) != 2 {
		t.Fatalf("expected 2 waves, got %d: %+v", len(waves), waves)
	}
	if len(waves[0]) != 2 || waves[0][0].Path != "m_link" || waves[0][1].Path != "symonly/leaf" {
		t.Fatalf("unexpected wave 0: %+v", waves[0])
	}
	if len(waves[1]) != 2 || waves[1][0].Path != "a_chain" || waves[1][1].Path != "b_dir" {
		t.Fatalf("unexpected wave 1: %+v", waves[1])
	}
}

func TestReadVersionEnforcesSmallCustomMaxFileBytes(t *testing.T) {
	root, err := fsops.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	root.SetMaxFileBytes(512)
	if err = root.WriteAtomic("big.txt", make([]byte, 1024), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err = ReadVersion(root, "big.txt", model.FileVersion{}, true); err == nil {
		t.Fatal("ReadVersion ignored SetMaxFileBytes(512) on 1024-byte file")
	}
}
