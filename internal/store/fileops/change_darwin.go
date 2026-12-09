//go:build darwin

package fileops

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

func renameNoReplaceNative(src, dst string) error {
	return unix.RenamexNp(src, dst, unix.RENAME_EXCL)
}

// RenameNoReplace atomically moves src to dst without replacing an existing entry.
func RenameNoReplace(src, dst string) error {
	return unix.RenameatxNp(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_EXCL)
}

// setFileModTimeByDescriptor stamps the open file through its descriptor.
// Darwin's futimes syscall takes the descriptor directly.
func setFileModTimeByDescriptor(f *os.File, modTime time.Time) error {
	stamp := unix.NsecToTimeval(modTime.UnixNano())
	return unix.Futimes(int(f.Fd()), []unix.Timeval{stamp, stamp})
}
