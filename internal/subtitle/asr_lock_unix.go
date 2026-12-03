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
	for {
		// Go's asynchronous preemption can interrupt flock(2) with EINTR;
		// retrying keeps a model install or delete from failing spuriously.
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func unlockASRFlatFile(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// asrFlatLockBusy reports whether a failed lock attempt lost a race for the
// lock rather than hitting a real I/O error.
func asrFlatLockBusy(err error) bool {
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}
