//go:build unix

package player

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"testing"

	"binggantv/internal/winproc"
)

// groupSignal records one cancellation-time signal to an FFmpeg process group.
type groupSignal struct {
	pgid int
	sig  syscall.Signal
}

// reapFFmpegOnFailure returns an idempotent early-failure cleanup. Cancellation
// goes through the same guarded cmd.Cancel callback os/exec uses, and the single
// wait tears the owned group down and reaps the owner, so cleanup never sends a
// raw signal to a PID that may already have been recycled. Once the command has
// been waited for, later cleanup calls do nothing.
func reapFFmpegOnFailure(t *testing.T, cmd *exec.Cmd, release func()) func() {
	t.Helper()
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			if cmd.ProcessState != nil {
				return
			}
			if err := cmd.Cancel(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Logf("cleanup cancel: %v", err)
			}
			_ = waitFFmpegHLSProcess(cmd, release)
		})
	}
	t.Cleanup(cleanup)
	return cleanup
}

// TestFFmpegCancelSignalsOwnedGroupOnlyWhileUnreaped pins the cancellation
// contract: while the helper is running, cmd.Cancel must SIGKILL the owned
// process group (whose leader is the winproc owner, not the direct helper), and
// once the group has been torn down and reaped, a late Cancel must not signal
// any process-group ID — that PID could already belong to a different process.
func TestFFmpegCancelSignalsOwnedGroupOnlyWhileUnreaped(t *testing.T) {
	original := ffmpegSignalProcessGroup
	t.Cleanup(func() { ffmpegSignalProcessGroup = original })

	var mu sync.Mutex
	var signals []groupSignal
	ffmpegSignalProcessGroup = func(pgid int, sig syscall.Signal) error {
		mu.Lock()
		signals = append(signals, groupSignal{pgid: pgid, sig: sig})
		mu.Unlock()
		return syscall.Kill(-pgid, sig)
	}
	recorded := func() []groupSignal {
		mu.Lock()
		defer mu.Unlock()
		return append([]groupSignal(nil), signals...)
	}

	// configureFFmpegProcess installs a Cancel callback, which os/exec only
	// accepts on a command built by exec.CommandContext, exactly like
	// newFFmpegCommand does for the real transmuxer.
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "sleep 30")
	configureFFmpegProcess(cmd)
	release, err := startFFmpegHLSProcess(cmd)
	if err != nil {
		t.Fatalf("start FFmpeg group: %v", err)
	}
	helperPID := cmd.Process.Pid
	// Early failures must never leave the helper behind, but cleanup has to use
	// the guarded cancellation path: a raw signal to the helper PID could target
	// a recycled process once the group has been reaped.
	reapFFmpegOnFailure(t, cmd, release)

	entry, ok := ffmpegGroupGuards.Load(cmd)
	if !ok {
		t.Fatal("started command has no process-group guard")
	}
	guard := entry.(*ffmpegGroupGuard)
	guard.mu.Lock()
	ownedPGID := guard.pgid
	guard.mu.Unlock()
	if ownedPGID <= 0 {
		t.Fatal("guard has no owned process-group ID")
	}
	if ownedPGID == helperPID {
		t.Fatalf("group cancellation targets the recyclable helper PID %d instead of the owner-anchored PGID", helperPID)
	}

	if err := cmd.Cancel(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("cancel live helper: %v", err)
	}
	signals = recorded()
	if len(signals) != 1 {
		t.Fatalf("live cancel sent %d group signals, want exactly 1: %+v", len(signals), signals)
	}
	if signals[0].pgid != ownedPGID {
		t.Fatalf("live cancel signaled PGID %d, want owned %d", signals[0].pgid, ownedPGID)
	}
	if signals[0].sig != syscall.SIGKILL {
		t.Fatalf("live cancel sent %v, want SIGKILL", signals[0].sig)
	}

	if err := waitFFmpegHLSProcess(cmd, release); err == nil {
		t.Fatal("killed helper exited without an error")
	}
	if _, stillGuarded := ffmpegGroupGuards.Load(cmd); stillGuarded {
		t.Fatal("guard survived the completed wait")
	}

	// os/exec may call Cancel once more after Wait reaps the command. That must
	// not reach syscall.Kill(-pgid) any more.
	before := len(recorded())
	err = cmd.Cancel()
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("post-reap cancel: %v", err)
	}
	if after := recorded(); len(after) != before {
		t.Fatalf("post-reap cancel signaled the process group: %+v", after[before:])
	}
}

// TestFFmpegFailureCleanupUsesGuardedCancel pins the early-failure cleanup: it
// cancels through the guarded callback (the owned group, never the recyclable
// helper PID), performs the single wait, and never signals again afterwards.
func TestFFmpegFailureCleanupUsesGuardedCancel(t *testing.T) {
	original := ffmpegSignalProcessGroup
	t.Cleanup(func() { ffmpegSignalProcessGroup = original })

	var mu sync.Mutex
	var signals []groupSignal
	ffmpegSignalProcessGroup = func(pgid int, sig syscall.Signal) error {
		mu.Lock()
		signals = append(signals, groupSignal{pgid: pgid, sig: sig})
		mu.Unlock()
		return syscall.Kill(-pgid, sig)
	}
	recorded := func() []groupSignal {
		mu.Lock()
		defer mu.Unlock()
		return append([]groupSignal(nil), signals...)
	}

	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "sleep 30")
	configureFFmpegProcess(cmd)
	release, err := startFFmpegHLSProcess(cmd)
	if err != nil {
		t.Fatalf("start FFmpeg group: %v", err)
	}
	cleanup := reapFFmpegOnFailure(t, cmd, release)
	helperPID := cmd.Process.Pid
	entry, ok := ffmpegGroupGuards.Load(cmd)
	if !ok {
		t.Fatal("started command has no process-group guard")
	}
	guard := entry.(*ffmpegGroupGuard)
	guard.mu.Lock()
	ownedPGID := guard.pgid
	guard.mu.Unlock()
	if ownedPGID <= 0 || ownedPGID == helperPID {
		t.Fatalf("guard PGID = %d, helper PID = %d; want an owner-anchored group", ownedPGID, helperPID)
	}

	cleanup()
	if cmd.ProcessState == nil {
		t.Fatal("early-failure cleanup did not wait for the helper")
	}
	for _, signal := range recorded() {
		if signal.pgid != ownedPGID {
			t.Fatalf("cleanup signaled PGID %d, want owned %d (helper PID %d)", signal.pgid, ownedPGID, helperPID)
		}
	}
	before := len(recorded())
	cleanup()
	if after := recorded(); len(after) != before {
		t.Fatalf("repeated cleanup signaled again: %+v", after[before:])
	}
}

// TestOwnedProcessGroupPublishesReapBarrierAfterWait pins the wait contract the
// Linux sleep holder relies on for Wave-7 R2-C5: the owned group's wait
// function publishes the caller's reap barrier only after cmd.Wait returned and
// the group was torn down, so a failed exit observation (unreadable /proc,
// seccomp-blocked waitid) can never suppress a timeout kill while the helper
// is still alive.
func TestOwnedProcessGroupPublishesReapBarrierAfterWait(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 0")
	pgid, waitFn, err := winproc.StartInOwnedProcessGroup(cmd, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pgid <= 0 {
		t.Fatalf("owned group PGID = %d, want a positive owner PID", pgid)
	}
	barriers := 0
	if err := waitFn(func() {
		barriers++
		if cmd.ProcessState == nil {
			t.Error("reap barrier published before cmd.Wait reaped the helper")
		}
	}); err != nil {
		t.Fatalf("owned group wait: %v", err)
	}
	if barriers != 1 {
		t.Fatalf("reap barrier ran %d times, want once", barriers)
	}
}
