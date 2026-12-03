//go:build unix

package winproc

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// TestStopProcessGroupWhenExitObservationFails verifies Codex 6.2 Sol High
// Review #3 Finding 2: the group is anchored by an unreaped owner from start,
// so cancellation still tears down every descendant even when the runtime
// exit observer never succeeds.
func TestStopProcessGroupWhenExitObservationFails(t *testing.T) {
	origWait := waitForGroupLeaderExitFn
	origKill := killProcessGroupFn
	t.Cleanup(func() {
		waitForGroupLeaderExitFn = origWait
		killProcessGroupFn = origKill
	})

	var mu = make(chan struct{}, 1)
	mu <- struct{}{}
	var killed []int
	waitForGroupLeaderExitFn = func(int) bool { return false }
	killProcessGroupFn = func(pid int) error {
		<-mu
		killed = append(killed, pid)
		mu <- struct{}{}
		return origKill(pid)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	pidFile := filepath.Join(t.TempDir(), "descendant.pid")
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `sleep 30 & echo $! > "$1"; sleep 30`, "sh", pidFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 5 * time.Second

	done := make(chan error, 1)
	go func() { done <- RunInProcessGroup(cmd) }()

	var descPID int
	pidDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(pidDeadline) {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if parsed, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && parsed > 0 {
				descPID = parsed
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if descPID <= 0 {
		cancel()
		<-done
		t.Fatal("timed out waiting for descendant pid file")
	}

	cancelStart := time.Now()
	cancel()
	err := <-done
	elapsed := time.Since(cancelStart)
	if err == nil {
		t.Fatal("RunInProcessGroup after cancellation = nil, want error")
	}
	if elapsed >= cmd.WaitDelay {
		t.Fatalf("RunInProcessGroup cancellation took %v, expected immediate termination before WaitDelay (%v)", elapsed, cmd.WaitDelay)
	}

	<-mu
	if len(killed) == 0 {
		t.Fatal("process group was never signaled when exit observation failed")
	}
	for _, pid := range killed {
		if pid == cmd.Process.Pid {
			t.Fatalf("signaled the helper's own pid %d; the group must be anchored by the unreaped owner", pid)
		}
	}
	mu <- struct{}{}

	deadline := time.Now().Add(2 * time.Second)
	for processRunning(t, descPID) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if processRunning(t, descPID) {
		_ = syscall.Kill(descPID, syscall.SIGKILL)
		t.Fatalf("descendant pid %d survived cancellation without exit observation", descPID)
	}
}

// TestRunInProcessGroupKillsDescendantsAfterCleanExitWithoutObservation
// verifies Finding 2's post-wait path: even when exit observation fails and the
// helper exits cleanly, surviving descendants are torn down through the
// unreaped owner and never leak.
func TestRunInProcessGroupKillsDescendantsAfterCleanExitWithoutObservation(t *testing.T) {
	origWait := waitForGroupLeaderExitFn
	origKill := killProcessGroupFn
	t.Cleanup(func() {
		waitForGroupLeaderExitFn = origWait
		killProcessGroupFn = origKill
	})
	waitForGroupLeaderExitFn = func(int) bool { return false }
	var killedOwner int
	killProcessGroupFn = func(pid int) error {
		killedOwner = pid
		return origKill(pid)
	}

	pidFile := filepath.Join(t.TempDir(), "descendant.pid")
	// The descendant keeps its stdout off the helper's pipe so cmd.Wait can
	// return without the exit observer; only the post-wait group teardown is
	// responsible for killing it.
	cmd := exec.Command("/bin/sh", "-c", `sleep 30 >/dev/null 2>&1 & echo $! > "$1"; echo "done"; exit 0`, "sh", pidFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out bytes.Buffer
	cmd.Stdout = &out

	if err := RunInProcessGroup(cmd); err != nil {
		t.Fatalf("RunInProcessGroup = %v (output=%q)", err, out.String())
	}
	if strings.TrimSpace(out.String()) != "done" {
		t.Fatalf("stdout = %q, want %q", out.String(), "done")
	}
	if killedOwner <= 0 {
		t.Fatal("process group was never signaled after the helper exited")
	}

	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read descendant pid: %v", err)
	}
	descPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || descPID <= 0 {
		t.Fatalf("invalid descendant pid %q: %v", rawPID, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for processRunning(t, descPID) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if processRunning(t, descPID) {
		_ = syscall.Kill(descPID, syscall.SIGKILL)
		t.Fatalf("descendant pid %d survived a clean helper exit", descPID)
	}
}

// TestStartInProcessGroupFailsWithoutOwnedGroup verifies Finding 2's start-time
// requirement: a requested private process group is never silently downgraded
// to an unowned one.
func TestStartInProcessGroupFailsWithoutOwnedGroup(t *testing.T) {
	origStart := startGroupOwnerFn
	t.Cleanup(func() { startGroupOwnerFn = origStart })
	startGroupOwnerFn = func() (*exec.Cmd, *os.File, error) {
		return nil, nil, errGroupOwnerUnavailable
	}

	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if _, _, err := StartInProcessGroup(cmd, nil); err == nil {
		t.Fatal("StartInProcessGroup = nil error without a process-group owner")
	}
	if cmd.Process != nil {
		t.Fatal("StartInProcessGroup started the command outside the requested group")
	}

	cmd = exec.Command("/bin/sh", "-c", "exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := RunInProcessGroup(cmd); err == nil {
		t.Fatal("RunInProcessGroup = nil error without a process-group owner")
	}
	if cmd.Process != nil {
		t.Fatal("RunInProcessGroup started the command outside the requested group")
	}
}

func TestWaitInProcessGroupHandlesNilAndRepeatedCalls(t *testing.T) {
	if err := WaitInProcessGroup(nil); err == nil {
		t.Fatal("WaitInProcessGroup(nil) = nil, want error")
	}

	origWait := waitForGroupLeaderExitFn
	origKill := killProcessGroupFn
	t.Cleanup(func() {
		waitForGroupLeaderExitFn = origWait
		killProcessGroupFn = origKill
	})

	observations := 0
	waitForGroupLeaderExitFn = func(int) bool {
		observations++
		return true
	}
	killProcessGroupFn = func(int) error {
		observations++
		return nil
	}

	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// A command started outside StartInProcessGroup has no owner; this legacy
	// path still relies on the pre-reap observer and is covered here.
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := WaitInProcessGroup(cmd); err != nil {
		t.Fatalf("first WaitInProcessGroup = %v", err)
	}
	if observations != 2 {
		t.Fatalf("first wait observed the process group %d times, want 2", observations)
	}
	if err := WaitInProcessGroup(cmd); err == nil {
		t.Fatal("second WaitInProcessGroup = nil, want exec: Wait was already called")
	}
	if observations != 2 {
		t.Fatalf("second wait observed the reaped process group %d times, want 2", observations)
	}
}

// TestOwnedGroupWaitDoesNotTurnCleanExitIntoWaitDelay verifies Codex 6.2 Sol
// High Review #3 Finding 3: the owned-group wait observes the direct helper's
// exit before killing the group, so a descendant that inherited stdout open
// cannot hold os/exec's pipe copiers until WaitDelay and turn an exit-0 helper
// into exec.ErrWaitDelay.
func TestOwnedGroupWaitDoesNotTurnCleanExitIntoWaitDelay(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "descendant.pid")
	cmd := exec.Command("/bin/sh", "-c", `sleep 30 & echo $! > "$1"; echo "done"; exit 0`, "sh", pidFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	var out bytes.Buffer
	cmd.Stdout = &out

	pgid, waitFn, err := StartInOwnedProcessGroup(cmd, nil)
	if err != nil {
		t.Fatal(err)
	}
	if waitFn == nil {
		t.Fatal("StartInOwnedProcessGroup returned no wait function")
	}
	if pgid == cmd.Process.Pid {
		t.Fatalf("owner pgid %d equals the helper pid; the group is not anchored", pgid)
	}

	start := time.Now()
	waitErr := waitFn(nil)
	elapsed := time.Since(start)
	if waitErr != nil {
		t.Fatalf("wait = %v, want nil (exec.ErrWaitDelay = %v)", waitErr, errors.Is(waitErr, exec.ErrWaitDelay))
	}
	if elapsed >= cmd.WaitDelay {
		t.Fatalf("wait took %v, expected group teardown before WaitDelay (%v)", elapsed, cmd.WaitDelay)
	}
	if strings.TrimSpace(out.String()) != "done" {
		t.Fatalf("stdout = %q, want %q", out.String(), "done")
	}

	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read descendant pid: %v", err)
	}
	descPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || descPID <= 0 {
		t.Fatalf("invalid descendant pid %q: %v", rawPID, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for processRunning(t, descPID) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if processRunning(t, descPID) {
		_ = syscall.Kill(descPID, syscall.SIGKILL)
		t.Fatalf("background descendant pid %d survived the owned-group wait", descPID)
	}
}

// TestRunInProcessGroupCancelKillsDescendantHoldingStdoutWhenObserverFails
// verifies that when waitForGroupLeaderExitFn fails (returns false) while cmd
// is still running, beforeReap has not yet flipped reaping=true before
// cmd.Wait(). Cancelling ctx mid-run must therefore invoke
// killProcessGroupFn(ownerPID) from cmd.Cancel, immediately killing a
// descendant holding stdout open so RunInProcessGroup returns well before
// WaitDelay (without exec.ErrWaitDelay).
func TestRunInProcessGroupCancelKillsDescendantHoldingStdoutWhenObserverFails(t *testing.T) {
	origWait := waitForGroupLeaderExitFn
	origKill := killProcessGroupFn
	origStart := startGroupOwnerFn
	t.Cleanup(func() {
		waitForGroupLeaderExitFn = origWait
		killProcessGroupFn = origKill
		startGroupOwnerFn = origStart
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	pidFile := filepath.Join(t.TempDir(), "descendant.pid")
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `sleep 30 & echo $! > "$1"; sleep 30`, "sh", pidFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 3 * time.Second
	var out bytes.Buffer
	cmd.Stdout = &out

	var ownerPID atomic.Int64
	var inCancel atomic.Bool
	var cancelKilledOwner atomic.Int32
	var observerOnce sync.Once
	observerReturned := make(chan struct{})

	startGroupOwnerFn = func() (*exec.Cmd, *os.File, error) {
		owner, pw, err := origStart()
		if err != nil {
			return nil, nil, err
		}
		ownerPID.Store(int64(owner.Process.Pid))
		// Wrap RunInProcessGroup's installed cmd.Cancel before cmd.Start()
		// launches os/exec's context watcher so we can attribute kills to
		// cmd.Cancel without racing on cmd.ProcessState.
		wrappedCancel := cmd.Cancel
		cmd.Cancel = func() error {
			inCancel.Store(true)
			defer inCancel.Store(false)
			return wrappedCancel()
		}
		return owner, pw, nil
	}
	waitForGroupLeaderExitFn = func(int) bool {
		observerOnce.Do(func() { close(observerReturned) })
		return false
	}
	killProcessGroupFn = func(pid int) error {
		if inCancel.Load() && int64(pid) == ownerPID.Load() {
			cancelKilledOwner.Add(1)
		}
		return origKill(pid)
	}

	done := make(chan error, 1)
	go func() { done <- RunInProcessGroup(cmd) }()

	select {
	case <-observerReturned:
	case <-time.After(3 * time.Second):
		cancel()
		<-done
		t.Fatal("timed out waiting for exit observer to return false")
	}

	var descPID int
	pidDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(pidDeadline) {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if parsed, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && parsed > 0 {
				descPID = parsed
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if descPID <= 0 {
		cancel()
		<-done
		t.Fatal("timed out waiting for descendant pid file")
	}

	cancelStart := time.Now()
	cancel()
	err := <-done
	elapsed := time.Since(cancelStart)

	if err == nil {
		t.Fatal("RunInProcessGroup after cancellation = nil, want error")
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("RunInProcessGroup hit exec.ErrWaitDelay (%v) after %v; descendant held stdout open past cancellation", err, elapsed)
	}
	if elapsed >= cmd.WaitDelay {
		t.Fatalf("RunInProcessGroup cancellation took %v, want immediate termination well before WaitDelay (%v)", elapsed, cmd.WaitDelay)
	}
	if got := cancelKilledOwner.Load(); got == 0 {
		t.Fatalf("cmd.Cancel never invoked killProcessGroupFn(ownerPID=%d) when exit observer failed", ownerPID.Load())
	}

	deadline := time.Now().Add(2 * time.Second)
	for processRunning(t, descPID) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if processRunning(t, descPID) {
		_ = syscall.Kill(descPID, syscall.SIGKILL)
		t.Fatalf("descendant pid %d survived mid-run cancellation when exit observer failed", descPID)
	}

	// After RunInProcessGroup has reaped ownerPID, invoking cmd.Cancel must not
	// signal -ownerPID again.
	killsBeforePostReap := cancelKilledOwner.Load()
	if cancelErr := cmd.Cancel(); !errors.Is(cancelErr, os.ErrProcessDone) {
		t.Fatalf("cmd.Cancel after RunInProcessGroup = %v, want os.ErrProcessDone", cancelErr)
	}
	if got := cancelKilledOwner.Load(); got != killsBeforePostReap {
		t.Fatalf("cmd.Cancel signaled ownerPID %d times after owner reap, want 0", got-killsBeforePostReap)
	}
}

// processRunning reports whether pid is still a live process. A container
// without an init reaper leaves a killed child as a zombie, which still
// accepts signal 0 forever; the kernel process state distinguishes the two.
// If ps fails to inspect the process while kill(pid, 0) still observes it,
// fail the test rather than misreporting a live descendant as gone.
func processRunning(t *testing.T, pid int) bool {
	t.Helper()
	if pid <= 0 || !ProcessIsAlive(pid) {
		return false
	}
	if raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		if end := strings.LastIndexByte(string(raw), ')'); end >= 0 && end+2 < len(raw) {
			state := raw[end+2]
			return state != 'Z' && state != 'X'
		}
	}
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		if killErr := syscall.Kill(pid, 0); killErr == nil || errors.Is(killErr, syscall.EPERM) {
			t.Fatalf("ps failed to inspect live pid %d: %v (kill(0)=%v)", pid, err, killErr)
		}
		return false
	}
	state := strings.TrimSpace(string(out))
	if state == "" {
		if killErr := syscall.Kill(pid, 0); killErr == nil || errors.Is(killErr, syscall.EPERM) {
			t.Fatalf("ps returned empty state for live pid %d (kill(0)=%v)", pid, killErr)
		}
		return false
	}
	return !strings.HasPrefix(state, "Z")
}

func TestJobHelpersHandleNilGuardsOnUnix(t *testing.T) {
	if _, err := StartInKillOnCloseJob(nil); err == nil {
		t.Fatal("StartInKillOnCloseJob(nil) = nil error, want error")
	}
	released := false
	if err := WaitInJob(nil, func() { released = true }); err == nil || !released {
		t.Fatalf("WaitInJob(nil, release) = %v, released=%v; want error and release", err, released)
	}
	if err := WaitInJob(nil, nil); err == nil {
		t.Fatal("WaitInJob(nil, nil) = nil error, want error")
	}
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start: %v", err)
	}
	if err := WaitInJob(cmd, nil); err != nil {
		t.Fatalf("WaitInJob(cmd, nil) = %v, want nil", err)
	}
}
