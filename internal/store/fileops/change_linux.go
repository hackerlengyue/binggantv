//go:build linux

package fileops

import (
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func renameNoReplaceNative(src, dst string) error {
	return unix.Renameat2(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE)
}

// setFileModTimeByDescriptor stamps the open file through its descriptor with
// utimensat(fd, NULL, times, 0). unix.Futimes cannot be used here: on Linux it
// resolves the descriptor through /proc/self/fd, which fails in a chroot that
// does not mount procfs and would turn a successful copy into an error.
func setFileModTimeByDescriptor(f *os.File, modTime time.Time) error {
	ts := [2]unix.Timespec{
		unix.NsecToTimespec(modTime.UnixNano()),
		unix.NsecToTimespec(modTime.UnixNano()),
	}
	_, _, errno := unix.Syscall6(unix.SYS_UTIMENSAT, f.Fd(), 0, uintptr(unsafe.Pointer(&ts[0])), 0, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}
