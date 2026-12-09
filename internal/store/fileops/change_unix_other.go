//go:build !windows && !darwin && !linux

package fileops

import (
	"errors"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func renameNoReplaceNative(src, dst string) error {
	return syscall.ENOSYS
}

// RenameNoReplace is the checked fallback on Unix targets without an atomic
// no-replace rename syscall.
func RenameNoReplace(src, dst string) error {
	if _, err := os.Lstat(dst); err == nil {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: os.ErrExist}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(src, dst)
}

func setFileModTimeByDescriptor(f *os.File, modTime time.Time) error {
	stamp := unix.NsecToTimeval(modTime.UnixNano())
	return unix.Futimes(int(f.Fd()), []unix.Timeval{stamp, stamp})
}
