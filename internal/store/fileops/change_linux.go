//go:build linux

package fileops

import (
	"errors"
	"fmt"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func renameNoReplaceNative(src, dst string) error {
	return unix.Renameat2(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE)
}

// RenameNoReplace atomically moves src to dst without replacing an existing
// entry, failing closed when the kernel or filesystem does not support
// RENAME_NOREPLACE.
func RenameNoReplace(src, dst string) error {
	err := renameNoReplaceNative(src, dst)
	if err == nil {
		return nil
	}
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) {
		return fmt.Errorf("文件系统不支持原子 no-replace 重命名：%w", err)
	}
	return err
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
