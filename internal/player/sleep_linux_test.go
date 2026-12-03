//go:build linux

package player

import (
	"os/exec"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// TestLinuxSleepHolderStopsOwnedGroup starts a real stdin-pipe inhibitor and
// stops it: closing our pipe end must end the helper and the holder's owned
// process group wait, with no hang and no zombie left behind.
func TestLinuxSleepHolderStopsOwnedGroup(t *testing.T) {
	h, err := startLinuxStdinPipeHolder("/bin/sh", "-c", "read _")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		h.stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("sleep holder stop blocked")
	}
	select {
	case <-h.done():
	case <-time.After(time.Second):
		t.Fatal("sleep holder never reported exit")
	}
}

// TestLinuxSleepHolderRestrictedExitObservationDoesNotDeadlock pins Wave-7
// R2-C5: when the pre-reap exit observer cannot see the helper (unreadable
// /proc under hidepid, a seccomp-blocked waitid, a restricted sandbox), the
// reap barrier must not be published before cmd.Wait returns. Publishing it
// early would make the guard refuse the grace-timeout SIGKILL while the helper
// is still alive, and stop() would block forever on the exited channel.
func TestLinuxSleepHolderRestrictedExitObservationDoesNotDeadlock(t *testing.T) {
	var waitRan atomic.Bool
	restoreStart := linuxStartOwnedGroup
	linuxStartOwnedGroup = func(cmd *exec.Cmd, beforeStart func(int)) (int, func(func()) error, error) {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			return 0, nil, err
		}
		pid := cmd.Process.Pid
		if beforeStart != nil {
			beforeStart(pid)
		}
		return pid, func(beforeReap func()) error {
			waitRan.Store(true)
			// This wait models an owned-group wait whose exit observer failed:
			// the helper is only reaped after the timeout kill, and the reap
			// barrier is published strictly afterwards.
			err := cmd.Wait()
			if beforeReap != nil {
				beforeReap()
			}
			return err
		}, nil
	}
	t.Cleanup(func() { linuxStartOwnedGroup = restoreStart })

	previousGrace := linuxSleepStopGrace
	linuxSleepStopGrace = 10 * time.Millisecond
	t.Cleanup(func() { linuxSleepStopGrace = previousGrace })

	h, err := startLinuxStdinPipeHolder("/bin/sh", "-c", "exec sleep 60")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		h.stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("stop deadlocked with an unobservable helper exit")
	}
	if !waitRan.Load() {
		t.Fatal("owned process-group wait was not used")
	}
}
