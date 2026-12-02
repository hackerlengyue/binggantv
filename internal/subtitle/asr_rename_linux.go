//go:build linux

package subtitle

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// asrRenameat2Fn is the syscall used by renameNoReplace. Tests replace it to
// model a kernel or filesystem that rejects RENAME_NOREPLACE.
var asrRenameat2Fn = unix.Renameat2

// renameNoReplace atomically moves src to dst without replacing an existing
// entry. Checking os.Stat first and then calling os.Rename has a TOCTOU window
// in which another process can create an entry at dst. When the kernel or the
// filesystem cannot provide the atomic primitive, the operation fails instead
// of degrading to that racy sequence: the caller keeps the candidate parked in
// the verification namespace, where no sweep can reach it.
func renameNoReplace(src, dst string) error {
	err := asrRenameat2Fn(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE)
	if err == nil {
		return nil
	}
	if asrRenameNoReplaceUnsupported(err) {
		return fmt.Errorf("文件系统不支持原子 no-replace 重命名：%w", err)
	}
	return err
}

// asrRenameNoReplaceUnsupported reports whether err means RENAME_NOREPLACE is
// unavailable on this kernel or filesystem. Such an error must never be
// recovered by a checked rename.
func asrRenameNoReplaceUnsupported(err error) bool {
	return errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP)
}
