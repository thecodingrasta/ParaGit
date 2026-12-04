//go:build windows

package fsops

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestWriteAtomicRetriesTransientWindowsSharingViolation(t *testing.T) {
	dir := t.TempDir()
	root, err := OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err = root.WriteAtomic("target.txt", []byte("initial"), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := syscall.UTF16PtrFromString(filepath.Join(dir, "target.txt"))
	if err != nil {
		t.Fatal(err)
	}
	// Hold target without FILE_SHARE_DELETE briefly to trigger ERROR_SHARING_VIOLATION on rename.
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(15 * time.Millisecond)
		_ = syscall.CloseHandle(h)
		close(released)
	}()
	if err = root.WriteAtomic("target.txt", []byte("updated"), 0600); err != nil {
		<-released
		t.Fatalf("WriteAtomic failed despite transient sharing violation release: %v", err)
	}
	<-released
	got, err := root.ReadFileLimit("target.txt", 1024)
	if err != nil || string(got) != "updated" {
		t.Fatalf("target.txt = %q %v, want updated", got, err)
	}
}
