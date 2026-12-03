//go:build !windows

package store

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

var quarantineNativeRenameFn = renameNoReplaceNative

func isRenameNoReplaceUnsupported(err error) bool {
	return errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.EINVAL)
}

// renameQuarantinedFile moves from to to without ever replacing an existing destination,
// matching the Windows MoveFileEx path. On macOS and Linux it uses the kernel's atomic
// no-replace rename (renameatx_np(RENAME_EXCL) / renameat2(RENAME_NOREPLACE)), which works
// even on filesystems that do not support hard links and never unlinks a replacement created
// at from.
//
// When the kernel or filesystem reports that atomic no-replace rename is unsupported
// (ENOSYS/ENOTSUP/EOPNOTSUPP/EINVAL), the move is refused with an error wrapping
// errors.ErrUnsupported and both paths are left exactly as they were. Older fallbacks built
// the move out of separate Lstat/Link/Rename calls, which cannot decide atomically whether a
// concurrent writer recreated the source or destination: they could either overwrite a newly
// created destination or unlink a replacement at the source. Losing a corrupt database is
// recoverable (a fresh one is created); deleting a live file that replaced it is not.
func renameQuarantinedFile(from, to string) error {
	err := quarantineNativeRenameFn(from, to)
	if err == nil {
		return nil
	}
	if isRenameNoReplaceUnsupported(err) {
		return &os.LinkError{Op: "quarantine", Old: from, New: to,
			Err: fmt.Errorf("atomic no-replace rename unsupported: %w", errors.Join(errors.ErrUnsupported, err))}
	}
	return &os.LinkError{Op: "quarantine", Old: from, New: to, Err: err}
}
