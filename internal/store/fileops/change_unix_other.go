//go:build !windows && !darwin && !linux

package fileops

import (
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func renameNoReplaceNative(src, dst string) error {
	return syscall.ENOSYS
}

func setFileModTimeByDescriptor(f *os.File, modTime time.Time) error {
	stamp := unix.NsecToTimeval(modTime.UnixNano())
	return unix.Futimes(int(f.Fd()), []unix.Timeval{stamp, stamp})
}
