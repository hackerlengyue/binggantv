//go:build darwin || linux || freebsd || netbsd || openbsd || dragonfly

package fileops

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// TryLockFileExclusive takes a non-blocking exclusive advisory flock on f,
// retrying EINTR from asynchronous preemption.
func TryLockFileExclusive(f *os.File) error {
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// UnlockFile releases an advisory flock on f, retrying EINTR.
func UnlockFile(f *os.File) error {
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_UN)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// IsLockBusy reports whether err indicates a non-blocking lock attempt lost a
// race to another holder rather than encountering an I/O failure.
func IsLockBusy(err error) bool {
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}

func openAndFlockPath(path string, how int) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = unix.Flock(int(file.Fd()), how)
		if err == nil {
			return file, nil
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		_ = file.Close()
		return nil, err
	}
}

func releaseFlockFile(file *os.File) func() {
	return func() {
		_ = UnlockFile(file)
		_ = file.Close()
	}
}

// LockPath takes a blocking advisory lock (exclusive or shared) on path.
func LockPath(path string, exclusive bool) (func(), error) {
	how := unix.LOCK_SH
	if exclusive {
		how = unix.LOCK_EX
	}
	file, err := openAndFlockPath(path, how)
	if err != nil {
		return nil, err
	}
	return releaseFlockFile(file), nil
}

// TryLockPath attempts a non-blocking advisory lock on path. ok=false with
// err=nil means another holder currently owns a conflicting lock.
func TryLockPath(path string, exclusive bool) (func(), bool, error) {
	how := unix.LOCK_SH | unix.LOCK_NB
	if exclusive {
		how = unix.LOCK_EX | unix.LOCK_NB
	}
	file, err := openAndFlockPath(path, how)
	if err != nil {
		if IsLockBusy(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return releaseFlockFile(file), true, nil
}
