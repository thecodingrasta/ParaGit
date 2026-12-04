package fsops

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

const DirectoryLinkStrategy = "junction"

func (r *Root) ReplaceDirectoryLink(name, target string) error {
	return r.ReplaceDirectoryLinkWithTemp(name, target, "")
}

func extendedWinPath(full string) string {
	if !strings.HasPrefix(full, `\\`) && filepath.VolumeName(full) != "" {
		return `\\?\` + full
	}
	return full
}

func (r *Root) ReplaceDirectoryLinkWithTemp(name, target, staging string) error {
	if err := r.guard(name, true); err != nil {
		return err
	}
	target = strings.TrimPrefix(target, `\\?\`)
	target = filepath.Clean(filepath.FromSlash(target))
	buffer, err := junctionBuffer(target)
	if err != nil {
		return err
	}
	if err = r.MkdirAll(path.Dir(name), 0700); err != nil {
		return err
	}
	temporary, err := r.atomicTemp(name, staging)
	if err != nil {
		return err
	}
	if err = r.backend.mkdir(temporary, 0700); err != nil {
		return err
	}
	defer r.backend.remove(temporary)
	beforeInfo, err := r.backend.lstat(temporary)
	if err != nil {
		return err
	}
	full := extendedWinPath(filepath.Join(r.Path, filepath.FromSlash(temporary)))
	pointer, err := syscall.UTF16PtrFromString(full)
	if err != nil {
		return err
	}
	handle, err := syscall.CreateFile(pointer, syscall.GENERIC_WRITE, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_OPEN_REPARSE_POINT|syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return &os.PathError{Op: "create-junction", Path: name, Err: err}
	}
	afterInfo, statErr := r.backend.lstat(temporary)
	if statErr != nil || !os.SameFile(beforeInfo, afterInfo) {
		_ = syscall.CloseHandle(handle)
		if statErr != nil {
			return statErr
		}
		return fmt.Errorf("staging directory changed before junction write: %s", temporary)
	}
	var returned uint32
	controlErr := syscall.DeviceIoControl(handle, 0x000900a4, &buffer[0], uint32(len(buffer)), nil, 0, &returned, nil)
	closeErr := syscall.CloseHandle(handle)
	if controlErr != nil {
		return fmt.Errorf("create NTFS junction: %w", controlErr)
	}
	if closeErr != nil {
		return closeErr
	}
	if err = r.guard(name, true); err != nil {
		return err
	}
	return r.backend.rename(temporary, name)
}

func (r *Root) createAtomicSymlink(target, temporary, destination string) error {
	if path.Dir(temporary) == path.Dir(destination) {
		return r.backend.symlink(target, temporary)
	}
	// The target is relative to the final link. Infer its kind there, then
	// create a link carrying the original relative spelling in the stage.
	var flags uint32
	if info, err := r.backend.root.Stat(path.Clean(path.Join(path.Dir(destination), target))); err == nil && info.IsDir() {
		flags = windows.SYMBOLIC_LINK_FLAG_DIRECTORY
	}
	target = filepath.FromSlash(target)
	full := extendedWinPath(filepath.Join(r.Path, filepath.FromSlash(temporary)))
	linkName, err := windows.UTF16PtrFromString(full)
	if err != nil {
		return err
	}
	targetName, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	const allowUnprivileged = 0x2
	err = windows.CreateSymbolicLink(linkName, targetName, flags|allowUnprivileged)
	if err == windows.ERROR_INVALID_PARAMETER {
		err = windows.CreateSymbolicLink(linkName, targetName, flags)
	}
	if err != nil {
		return &os.LinkError{Op: "symlink", Old: target, New: temporary, Err: err}
	}
	return nil
}
