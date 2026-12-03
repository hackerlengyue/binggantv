//go:build !windows

package preview

import (
	"errors"
	"os"
	"syscall"
)

func openPreviewFile(name string) (*os.File, error) { return os.Open(name) }

func openPreviewFileNoFollow(name string) (*os.File, error) {
	return os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

func createExclusiveRegularFile(name string) (*os.File, error) {
	return os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
}

func openPreviewFileForSync(name string) (*os.File, error) {
	return openPreviewFileNoFollow(name)
}

func thumbFileIdentity(info os.FileInfo) (dev, ino uint64, ok bool) {
	if info == nil {
		return 0, 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), true
}

// thumbPathIdentity reads the identity of the file at path. Unix FileInfo
// already carries dev/inode from the Lstat the caller performed, so no extra
// open is needed; path is accepted for the Windows implementation.
func thumbPathIdentity(_ string, info os.FileInfo) (dev, ino uint64, ok bool) {
	return thumbFileIdentity(info)
}

// syncDirectory returns false without an error when the filesystem does not
// support directory fsync. Callers must keep any rollback copy in that case.
func syncDirectory(dir string) (bool, error) {
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return false, err
	}
	syncErr := f.Sync()
	if err := f.Close(); err != nil {
		return false, err
	}
	if errors.Is(syncErr, syscall.EINVAL) || errors.Is(syncErr, syscall.ENOTSUP) || errors.Is(syncErr, syscall.ENOSYS) {
		return false, nil
	}
	return syncErr == nil, syncErr
}
