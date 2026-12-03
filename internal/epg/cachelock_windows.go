//go:build windows

package epg

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// cacheDirLockName is the advisory lock file that serializes disk-cache
// reads and mutations between processes sharing one cache directory. It
// deliberately matches none of the guide, sidecar or scratch-file naming rules,
// so cache inventory, pruning and clearing never treat it as cache content.
const cacheDirLockName = "kankan-epg-cache.lock"

// lockCacheDir takes an exclusive advisory lock on dir. The returned function
// releases it. Windows releases the lock if the process dies, so a crash cannot
// leave the cache directory permanently locked.
func lockCacheDir(dir string) (func(), error) {
	return lockCacheDirMode(dir, windows.LOCKFILE_EXCLUSIVE_LOCK)
}

// rlockCacheDir takes a shared advisory lock on dir so readers observe a
// consistent (guide, sidecars) pair without blocking concurrent readers.
func rlockCacheDir(dir string) (func(), error) {
	return lockCacheDirMode(dir, 0)
}

// tryRLockCacheDir attempts a shared advisory lock without waiting. ok=false
// with err=nil means a writer currently holds the directory exclusively; a
// non-nil err means the lock file itself could not be opened or locked, so
// callers must fail closed rather than retry.
func tryRLockCacheDir(dir string) (func(), bool, error) {
	file, err := os.OpenFile(filepath.Join(dir, cacheDirLockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	handle := windows.Handle(file.Fd())
	overlapped := new(windows.Overlapped)
	if err := windows.LockFileEx(handle, windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, overlapped); err != nil {
		_ = file.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() {
		_ = windows.UnlockFileEx(handle, 0, 1, 0, overlapped)
		_ = file.Close()
	}, true, nil
}

// tryLockCacheDir attempts an exclusive advisory lock without waiting. ok=false
// with err=nil means another reader or writer holds the directory; a non-nil
// err means the lock file itself could not be opened or locked, so callers must
// fail closed rather than retry.
func tryLockCacheDir(dir string) (func(), bool, error) {
	file, err := os.OpenFile(filepath.Join(dir, cacheDirLockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	handle := windows.Handle(file.Fd())
	overlapped := new(windows.Overlapped)
	if err := windows.LockFileEx(handle, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, overlapped); err != nil {
		_ = file.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() {
		_ = windows.UnlockFileEx(handle, 0, 1, 0, overlapped)
		_ = file.Close()
	}, true, nil
}

func lockCacheDirMode(dir string, flags uint32) (func(), error) {
	file, err := os.OpenFile(filepath.Join(dir, cacheDirLockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	handle := windows.Handle(file.Fd())
	overlapped := new(windows.Overlapped)
	if err := windows.LockFileEx(handle, flags, 0, 1, 0, overlapped); err != nil {
		_ = file.Close()
		return nil, err
	}
	return func() {
		_ = windows.UnlockFileEx(handle, 0, 1, 0, overlapped)
		_ = file.Close()
	}, nil
}
