//go:build linux || darwin

package fsops

const DirectoryLinkStrategy = "symlink"

func (r *Root) ReplaceDirectoryLink(name, target string) error {
	return r.ReplaceDirectoryLinkWithTemp(name, target, "")
}

func (r *Root) ReplaceDirectoryLinkWithTemp(name, target, staging string) error {
	return r.ReplaceSymlinkWithTemp(name, target, true, staging)
}

func (r *Root) createAtomicSymlink(target, temporary, _ string) error {
	return r.backend.symlink(target, temporary)
}
