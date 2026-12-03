//go:build !windows

package epg

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// cacheDirLockName is the advisory lock file that serializes disk-cache
// reads and mutations between processes sharing one cache directory. It
// deliberately matches none of the guide, sidecar or scratch-file naming rules,
// so cache inventory, pruning and clearing never treat it as cache content.
const cacheDirLockName = "kankan-epg-cache.lock"

// lockCacheDir takes an exclusive advisory lock on dir. The returned function
// releases it. The kernel drops the lock if the process dies, so a crash cannot
// leave the cache directory permanently locked.
func lockCacheDir(dir string) (func(), error) {
	return flockCacheDir(dir, unix.LOCK_EX)
}

// rlockCacheDir takes a shared advisory lock on dir so readers observe a
// consistent (guide, sidecars) pair without blocking concurrent readers.
func rlockCacheDir(dir string) (func(), error) {
	return flockCacheDir(dir, unix.LOCK_SH)
}

// tryRLockCacheDir attempts a shared advisory lock without waiting. ok=false
// with err=nil means a writer currently holds the directory exclusively;
// a non-nil err means the lock file itself could not be opened or locked, so
// callers must fail closed rather than retry.
func tryRLockCacheDir(dir string) (func(), bool, error) {
	file, err := os.OpenFile(filepath.Join(dir, cacheDirLockName), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, false, err
	}
	for {
		err = unix.Flock(int(file.Fd()), unix.LOCK_SH|unix.LOCK_NB)
		if err == nil {
			break
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() {
		_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
		_ = file.Close()
	}, true, nil
}

// tryLockCacheDir attempts an exclusive advisory lock without waiting. ok=false
// with err=nil means another reader or writer holds the directory; a non-nil
// err means the lock file itself could not be opened or locked, so callers must
// fail closed rather than retry.
func tryLockCacheDir(dir string) (func(), bool, error) {
	file, err := os.OpenFile(filepath.Join(dir, cacheDirLockName), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, false, err
	}
	for {
		err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() {
		_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
		_ = file.Close()
	}, true, nil
}

func flockCacheDir(dir string, how int) (func(), error) {
	file, err := os.OpenFile(filepath.Join(dir, cacheDirLockName), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = unix.Flock(int(file.Fd()), how)
		if err == nil {
			break
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		_ = file.Close()
		return nil, err
	}
	return func() {
		_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
		_ = file.Close()
	}, nil
}
