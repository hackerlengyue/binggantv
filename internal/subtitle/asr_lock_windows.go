//go:build windows

package subtitle

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// lockASRFlatFile takes an exclusive, non-blocking byte-range lock with
// LockFileEx. The kernel releases it when the handle closes or the process
// exits, so a crash can never leave a lock another process must steal. The
// first byte is enough: every participant locks the same range.
func lockASRFlatFile(f *os.File) error {
	overlapped := new(windows.Overlapped)
	return windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, overlapped)
}

func unlockASRFlatFile(f *os.File) error {
	overlapped := new(windows.Overlapped)
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, overlapped)
}

// asrFlatLockBusy reports whether a failed lock attempt lost a race for the
// lock rather than hitting a real I/O error.
func asrFlatLockBusy(err error) bool {
	return errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}
