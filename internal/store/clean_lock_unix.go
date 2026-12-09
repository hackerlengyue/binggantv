//go:build unix

package store

import (
	"errors"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

type cleanStampLock struct {
	file *os.File
}

func openCleanStampLock(lockPath string) (*cleanStampLock, error) {
	fd, err := unix.Open(lockPath, unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), lockPath)
	if f == nil {
		_ = unix.Close(fd)
		return nil, errors.New("invalid clean lock file descriptor")
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, errors.New("clean lock path must be a regular file")
	}
	if !fileHasSingleHardLink(f) {
		_ = f.Close()
		return nil, errors.New("clean lock path must not have multiple hard links")
	}
	if info.Mode().Perm() != 0o600 {
		if err := f.Chmod(0o600); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return &cleanStampLock{file: f}, nil
}

func fileHasSingleHardLink(f *os.File) bool {
	if f == nil {
		return false
	}
	var st unix.Stat_t
	err := unix.Fstat(int(f.Fd()), &st)
	runtime.KeepAlive(f)
	return err == nil && st.Nlink == 1
}

func checkSingleHardLinkPath(path string) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	if st.Nlink > 1 {
		return errors.New("database and sidecars must not have multiple hard links")
	}
	return nil
}

func flockRetry(fd int, how int) error {
	for {
		err := unix.Flock(fd, how)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

func (l *cleanStampLock) tryLockExclusive() (bool, error) {
	if l == nil || l.file == nil {
		return false, errors.New("clean lock closed")
	}
	err := flockRetry(int(l.file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	runtime.KeepAlive(l.file)
	if err == nil {
		if !fileHasSingleHardLink(l.file) {
			_ = flockRetry(int(l.file.Fd()), unix.LOCK_UN)
			runtime.KeepAlive(l.file)
			return false, errors.New("clean lock path must not have multiple hard links")
		}
		return true, nil
	}
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return false, nil
	}
	return false, err
}

func (l *cleanStampLock) lockShared() error {
	if l == nil || l.file == nil {
		return errors.New("clean lock closed")
	}
	err := flockRetry(int(l.file.Fd()), unix.LOCK_SH)
	runtime.KeepAlive(l.file)
	if err != nil {
		return err
	}
	if !fileHasSingleHardLink(l.file) {
		_ = flockRetry(int(l.file.Fd()), unix.LOCK_UN)
		runtime.KeepAlive(l.file)
		return errors.New("clean lock path must not have multiple hard links")
	}
	return nil
}

func (l *cleanStampLock) downgradeToShared() error {
	// BSD flock atomically downgrades LOCK_EX -> LOCK_SH on the same open file description.
	return l.lockShared()
}

func (l *cleanStampLock) tryUpgradeToExclusive() (bool, error) {
	return l.tryLockExclusive()
}

func openRegularNoFollow(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	if f == nil {
		_ = unix.Close(fd)
		return nil, errors.New("invalid file descriptor")
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, errors.New("path is not a regular file")
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func (l *cleanStampLock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	return f.Close()
}
