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

func lockThumbCacheFileContext(ctx context.Context, path string) (func(), func() (thumbCacheDirStamp, bool), error) {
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
			// touch records a committed mutation for other processes: the holder
			// overwrites the fixed-width monotonic generation token at offset 0,
			// so the observable state always changes and the file never grows
			// past thumbCacheLockTokenSize. The stamp is read through this
			// handle, not by path: NTFS may not refresh the directory entry
			// os.Stat consults until the write handle is flushed or closed, so a
			// path-based stat here would record the pre-write state and make
			// this manager's own commit look like an external change.
			touch := func() (thumbCacheDirStamp, bool) {
				cur, have := readThumbCacheLockToken(handle)
				next := nextThumbCacheLockToken(cur, have)
				if _, err := windows.SetFilePointer(handle, 0, nil, windows.FILE_BEGIN); err != nil {
					return thumbCacheDirStamp{}, false
				}
				var written uint32
				if err := windows.WriteFile(handle, next[:], &written, nil); err != nil || written != uint32(len(next)) {
					return thumbCacheDirStamp{}, false
				}
				// Legacy holders appended bytes; clamp any such file back to the
				// fixed token width so this metadata file stays bounded.
				if err := windows.SetEndOfFile(handle); err != nil {
					return thumbCacheDirStamp{}, false
				}
				// Flush so the content (and the metadata other processes read)
				// is durable before the stamp is taken from the live handle.
				_ = windows.FlushFileBuffers(handle)
				var info windows.ByHandleFileInformation
				if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
					return thumbCacheDirStamp{}, false
				}
				return thumbCacheWindowsStamp(&info, next), true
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

// readThumbCacheLockToken reads the fixed-width mutation token through the
// open lock handle. An empty, short (legacy) or unreadable file reports
// have=false so the next token starts a fresh random epoch.
func readThumbCacheLockToken(handle windows.Handle) (thumbCacheLockToken, bool) {
	var token thumbCacheLockToken
	if _, err := windows.SetFilePointer(handle, 0, nil, windows.FILE_BEGIN); err != nil {
		return token, false
	}
	var read uint32
	if err := windows.ReadFile(handle, token[:], &read, nil); err != nil || read != uint32(len(token)) {
		return token, false
	}
	return token, true
}

// thumbCacheWindowsStamp converts handle metadata and the token just written
// into the same observable state thumbCacheChangeStamp reads by path, so a
// stamp recorded from the handle compares equal to the file after the lock is
// released.
func thumbCacheWindowsStamp(info *windows.ByHandleFileInformation, token thumbCacheLockToken) thumbCacheDirStamp {
	return thumbCacheDirStamp{
		modTime: time.Unix(0, info.LastWriteTime.Nanoseconds()),
		size:    thumbWindowsFileSize(info),
		token:   token,
	}
}

func thumbWindowsFileSize(info *windows.ByHandleFileInformation) int64 {
	return int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow)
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
