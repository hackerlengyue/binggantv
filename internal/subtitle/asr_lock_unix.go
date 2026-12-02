//go:build darwin || linux || freebsd || netbsd || openbsd || dragonfly

package subtitle

import (
	"errors"
	"os"
	"syscall"
)

// lockASRFlatFile takes an exclusive, non-blocking flock on the model-root
// lock file. The kernel owns the lock, so a crashed process can never leave a
// stale lock behind, and two processes can never steal each other's live lock.
// The file description stays open for as long as the lock is held.
func lockASRFlatFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

func unlockASRFlatFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

// asrFlatLockBusy reports whether a failed lock attempt lost a race for the
// lock rather than hitting a real I/O error.
func asrFlatLockBusy(err error) bool {
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}
