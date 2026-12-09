//go:build windows

package fileops

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// TryLockFileExclusive takes a non-blocking exclusive byte-range lock on byte 0 of f.
func TryLockFileExclusive(f *os.File) error {
	overlapped := new(windows.Overlapped)
	return windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, overlapped,
	)
}

// UnlockFile releases the byte-range lock on byte 0 of f.
func UnlockFile(f *os.File) error {
	overlapped := new(windows.Overlapped)
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, overlapped)
}

// IsLockBusy reports whether err indicates a non-blocking lock attempt lost a
// race to another holder rather than encountering an I/O failure.
func IsLockBusy(err error) bool {
	return errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}

func openAndLockPath(path string, flags uint32) (*os.File, *windows.Overlapped, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, nil, err
	}
	overlapped := new(windows.Overlapped)
	if err := windows.LockFileEx(windows.Handle(file.Fd()), flags, 0, 1, 0, overlapped); err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	return file, overlapped, nil
}

func releaseWinLockFile(file *os.File, overlapped *windows.Overlapped) func() {
	handle := windows.Handle(file.Fd())
	return func() {
		_ = windows.UnlockFileEx(handle, 0, 1, 0, overlapped)
		_ = file.Close()
	}
}

// LockPath takes a blocking advisory lock (exclusive or shared) on path.
func LockPath(path string, exclusive bool) (func(), error) {
	var flags uint32
	if exclusive {
		flags = windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	file, overlapped, err := openAndLockPath(path, flags)
	if err != nil {
		return nil, err
	}
	return releaseWinLockFile(file, overlapped), nil
}

// TryLockPath attempts a non-blocking advisory lock on path. ok=false with
// err=nil means another holder currently owns a conflicting lock.
func TryLockPath(path string, exclusive bool) (func(), bool, error) {
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if exclusive {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	file, overlapped, err := openAndLockPath(path, flags)
	if err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return releaseWinLockFile(file, overlapped), true, nil
}
