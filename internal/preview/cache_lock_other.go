//go:build !windows

package preview

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func lockThumbCacheFileContext(ctx context.Context, path string) (func(), func() (thumbCacheDirStamp, bool), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		if isReadOnlyCacheLockError(err) {
			return nil, nil, formatLockError(err)
		}
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = &os.PathError{Op: "lock", Path: path, Err: errFileNotRegular}
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				// Cancelled while the lock was being acquired: drop it instead of
				// handing it to a caller whose work is abandoned.
				_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
				_ = f.Close()
				return nil, nil, ctxErr
			}
			// touch records a committed mutation for other processes: the holder
			// overwrites a fixed-width monotonic generation token at offset 0, so
			// the observable state always changes and the file never grows past
			// thumbCacheLockTokenSize. The token is read back through this
			// descriptor, which always reflects the write.
			touch := func() (thumbCacheDirStamp, bool) {
				var cur thumbCacheLockToken
				n, readErr := f.ReadAt(cur[:], 0)
				have := readErr == nil && n == len(cur)
				next := nextThumbCacheLockToken(cur, have)
				if _, err := unix.Pwrite(int(f.Fd()), next[:], 0); err != nil {
					return thumbCacheDirStamp{}, false
				}
				// Legacy holders appended bytes; clamp any such file back to the
				// fixed token width so this metadata file stays bounded.
				if err := f.Truncate(thumbCacheLockTokenSize); err != nil {
					return thumbCacheDirStamp{}, false
				}
				info, err := f.Stat()
				if err != nil {
					return thumbCacheDirStamp{}, false
				}
				return thumbCacheDirStamp{modTime: info.ModTime(), size: info.Size(), token: next}, true
			}
			return func() { _ = f.Close() }, touch, nil
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			_ = f.Close()
			return nil, nil, err
		}
		timer := time.NewTimer(thumbCacheLockPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = f.Close()
			return nil, nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func isReadOnlyCacheLockError(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS)
}

// thumbDirectoryIdentity returns a stable in-process key for the directory at
// dir. Unix exposes the directory's dev/inode through Stat; a failure falls back
// to the resolved path so callers still get a usable key.
func thumbDirectoryIdentity(dir string) (string, bool) {
	info, err := os.Stat(dir)
	if err != nil {
		return "", false
	}
	dev, ino, ok := thumbFileIdentity(info)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("%d:%d", dev, ino), true
}
