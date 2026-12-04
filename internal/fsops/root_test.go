package fsops

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOwnedStagingPreservesDirectorySymlinkKind(t *testing.T) {
	root, err := OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err = root.ProbeSymlink(); err != nil {
		t.Skipf("source symlink creation is unavailable: %v", err)
	}
	if err = root.WriteAtomic("targets/nested/check.txt", []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	const token = "0123456789abcdef0123456789abcdef"
	if err = root.StartWriteStaging(token); err != nil {
		t.Fatal(err)
	}
	const link = "consumer/link"
	if err = root.ReplaceSymlinkWithTemp(link, "../targets/nested", false, OwnedWritePath(token, link)); err != nil {
		t.Fatal(err)
	}
	if err = root.FinishWriteStaging(token); err != nil {
		t.Fatal(err)
	}
	if body, readErr := os.ReadFile(filepath.Join(root.Path, "consumer", "link", "check.txt")); readErr != nil || string(body) != "data" {
		t.Fatalf("relative directory link lost its target: %q %v", body, readErr)
	}
}

func TestPathValidation(t *testing.T) {
	for _, name := range []string{"../x", "/x", "C:/x", "a/../../x", "a\\b", ".git/config", ".paragit/x", "a/.git/x", "a/CON.txt", "a./b", "a:b", "a\nfile", "a//b", ""} {
		if ValidateSourcePath(name) == nil {
			t.Errorf("accepted %q", name)
		}
	}
	for _, name := range []string{"a/file.txt", "src/a b.cs", "README.md", ".env.example"} {
		if err := ValidateSourcePath(name); err != nil {
			t.Fatal(name, err)
		}
	}
}
func TestRejectsSymlinkParentsAndDoesNotTouchTarget(t *testing.T) {
	d := t.TempDir()
	outside := t.TempDir()
	root, err := OpenRoot(d)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err = os.Symlink(outside, filepath.Join(d, "link")); err != nil {
		t.Skip("symlink permission unavailable:", err)
	}
	if err = root.WriteAtomic("link/escape", []byte("bad"), 0600); err == nil {
		t.Fatal("followed parent symlink")
	}
	if _, err = os.Stat(filepath.Join(outside, "escape")); !os.IsNotExist(err) {
		t.Fatal("outside file written")
	}
}
func TestAtomicReplacementDoesNotEditHardlinkTarget(t *testing.T) {
	d := t.TempDir()
	target := filepath.Join(t.TempDir(), "source")
	os.WriteFile(target, []byte("old"), 0600)
	if err := os.Link(target, filepath.Join(d, "file")); err != nil {
		t.Skip(err)
	}
	root, _ := OpenRoot(d)
	defer root.Close()
	if err := root.WriteAtomic("file", []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(target)
	if string(b) != "old" {
		t.Fatal("shared inode modified")
	}
}
func TestRejectsInvalidUTF8Paths(t *testing.T) {
	if ValidateSourcePath(string([]byte{'a', 0xff})) == nil {
		t.Fatal("path cannot round-trip through JSON")
	}
}

func TestRejectsWindowsSuperscriptDevices(t *testing.T) {
	for _, name := range []string{"COM¹", "LPT².txt", "COM³/file"} {
		if ValidateSourcePath(name) == nil {
			t.Errorf("accepted Windows device path %q", name)
		}
	}
}

func TestRejectsReservedWindows83ShortNames(t *testing.T) {
	for _, name := range []string{
		"GIT~1/config",
		"GIT~2/hooks/post-commit",
		"gi7eba~1/hooks/pre-commit",
		"PARAGI~1/manifest.json",
		"pa12ab~3/journal.json",
		".paragit/manifest.json",
		"sub/GIT~2/HEAD",
	} {
		if ValidateSourcePath(name) == nil {
			t.Errorf("accepted reserved short-name path %q", name)
		}
	}
	for _, name := range []string{
		"docs/report~1.md",
		"~notes/readme.txt",
		"mygit~1/a.txt",
		"git~abc/file.txt",
	} {
		if err := ValidateSourcePath(name); err != nil {
			t.Errorf("rejected safe path %q: %v", name, err)
		}
	}
}

func TestReplaceDirectoryLinkWorksAtLongRootPath(t *testing.T) {
	if DirectoryLinkStrategy != "junction" {
		t.Skip("Windows junction long-path check")
	}
	base := t.TempDir()
	longRoot := filepath.Join(base, "segment-0123456789abcdef", "segment-0123456789abcdef", "segment-0123456789abcdef", "segment-0123456789abcdef", "segment-0123456789abcdef", "segment-0123456789abcdef", "lane")
	if err := os.MkdirAll(longRoot, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := OpenRoot(longRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	target := filepath.Join(base, "shared-target")
	if err = os.MkdirAll(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(target, "ok.txt"), []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	const token = "0123456789abcdef0123456789abcdef"
	if err = root.StartWriteStaging(token); err != nil {
		t.Fatal(err)
	}
	if err = root.ReplaceDirectoryLinkWithTemp("deps/packages", target, OwnedWritePath(token, "deps/packages")); err != nil {
		t.Fatalf("ReplaceDirectoryLinkWithTemp at %d-char root failed: %v", len(longRoot), err)
	}
	if body, readErr := os.ReadFile(filepath.Join(longRoot, "deps", "packages", "ok.txt")); readErr != nil || string(body) != "ok" {
		t.Fatalf("junction target unreadable: %q %v", body, readErr)
	}
}
