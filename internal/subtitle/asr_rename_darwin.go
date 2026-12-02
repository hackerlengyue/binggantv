//go:build darwin

package subtitle

import "golang.org/x/sys/unix"

// renameNoReplace atomically moves src to dst without ever replacing an
// existing entry. Checking os.Stat first and then calling os.Rename has a
// TOCTOU window in which another process can create an empty directory at dst,
// which rename(2) would silently replace.
func renameNoReplace(src, dst string) error {
	return unix.RenameatxNp(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_EXCL)
}
