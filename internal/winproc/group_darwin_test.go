//go:build darwin

package winproc

import (
	"os/exec"
	"testing"

	"golang.org/x/sys/unix"
)

func TestWaitForGroupLeaderExitRetriesRegistrationEINTR(t *testing.T) {
	origKevent := keventFn
	t.Cleanup(func() { keventFn = origKevent })

	regAttempts := 0
	waitAttempts := 0
	keventFn = func(kq int, changes, events []unix.Kevent_t, timeout *unix.Timespec) (int, error) {
		if len(changes) > 0 {
			regAttempts++
			if regAttempts < 3 {
				return 0, unix.EINTR
			}
			return 0, nil
		}
		waitAttempts++
		if waitAttempts == 1 {
			return 0, unix.EINTR
		}
		events[0].Fflags = unix.NOTE_EXIT
		return 1, nil
	}

	if !waitForGroupLeaderExitOnQueue(0, 12345) {
		t.Fatal("waitForGroupLeaderExitOnQueue returned false after EINTR retries")
	}
	if regAttempts != 3 {
		t.Fatalf("registration attempts = %d, want 3", regAttempts)
	}
	if waitAttempts != 2 {
		t.Fatalf("wait attempts = %d, want 2", waitAttempts)
	}

	// EINTR followed by ESRCH on registration means the leader already exited.
	regAttempts = 0
	keventFn = func(kq int, changes, events []unix.Kevent_t, timeout *unix.Timespec) (int, error) {
		regAttempts++
		if regAttempts == 1 {
			return 0, unix.EINTR
		}
		return 0, unix.ESRCH
	}
	if !waitForGroupLeaderExitOnQueue(0, 12345) {
		t.Fatal("waitForGroupLeaderExitOnQueue returned false on EINTR -> ESRCH")
	}
	if regAttempts != 2 {
		t.Fatalf("ESRCH registration attempts = %d, want 2", regAttempts)
	}

	// Non-EINTR/non-ESRCH registration errors fail immediately.
	regAttempts = 0
	keventFn = func(kq int, changes, events []unix.Kevent_t, timeout *unix.Timespec) (int, error) {
		regAttempts++
		return 0, unix.EACCES
	}
	if waitForGroupLeaderExitOnQueue(0, 12345) {
		t.Fatal("waitForGroupLeaderExitOnQueue returned true on EACCES")
	}
	if regAttempts != 1 {
		t.Fatalf("EACCES registration attempts = %d, want 1", regAttempts)
	}
}

func TestWaitForGroupLeaderExitSysctlFallbackObservesUnreapedZombie(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Wait() }()

	if !waitForGroupLeaderExitSysctl(cmd.Process.Pid) {
		t.Fatalf("waitForGroupLeaderExitSysctl(%d) = false, want true before reap", cmd.Process.Pid)
	}
	if cmd.ProcessState != nil {
		t.Fatal("cmd was unexpectedly reaped before cmd.Wait")
	}
}
