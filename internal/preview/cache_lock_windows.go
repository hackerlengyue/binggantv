package preview

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// thumbCacheLockOffset is the byte LockFileEx guards. It sits far past any
// append the holder makes to the lock file for change detection, so a write
// through the owning handle can never collide with the locked range.
const thumbCacheLockOffset = 0x7FFF0000

func lockThumbCacheFileContext(ctx context.Context, path string) (func(), func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	path, err := normalizeWindowsPreviewPath(path)
	if err != nil {
		return nil, nil, err
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, nil, err
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		if isReadOnlyCacheLockError(err) {
			return nil, nil, formatLockError(err)
		}
		return nil, nil, &os.PathError{Op: "open lock", Path: path, Err: err}
	}
	var info windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(handle, &info)
	if err == nil && info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		err = errFileNotRegular
	}
	if err != nil {
		_ = windows.CloseHandle(handle)
		return nil, nil, &os.PathError{Op: "lock", Path: path, Err: err}
	}
	for {
		var lock windows.Overlapped
		lock.Offset = thumbCacheLockOffset
		err = windows.LockFileEx(handle, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &lock)
		if err == nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				// Cancelled while the lock was being acquired: drop it instead of
				// handing it to a caller whose work is abandoned.
				_ = windows.UnlockFileEx(handle, 0, 1, 0, &lock)
				_ = windows.CloseHandle(handle)
				return nil, nil, ctxErr
			}
			// touch records a committed mutation for other processes: the lock
			// file only grows while its holder changes the cache directory.
			touch := func() {
				if _, err := windows.SetFilePointer(handle, 0, nil, windows.FILE_END); err != nil {
					return
				}
				var written uint32
				_ = windows.WriteFile(handle, []byte{0}, &written, nil)
			}
			return func() {
				_ = windows.UnlockFileEx(handle, 0, 1, 0, &lock)
				_ = windows.CloseHandle(handle)
			}, touch, nil
		}
		if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			_ = windows.CloseHandle(handle)
			return nil, nil, &os.PathError{Op: "lock", Path: path, Err: err}
		}
		timer := time.NewTimer(thumbCacheLockPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = windows.CloseHandle(handle)
			return nil, nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func isReadOnlyCacheLockError(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_WRITE_PROTECT) ||
		errors.Is(err, os.ErrPermission)
}

// thumbDirectoryIdentity returns a stable in-process key for the directory at
// dir from its volume serial number and file index, read through an open
// handle. A failure falls back to the resolved path so callers still get a
// usable key.
func thumbDirectoryIdentity(dir string) (string, bool) {
	dev, ino, ok := thumbOpenIdentity(dir, true)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("%d:%d", dev, ino), true
}
