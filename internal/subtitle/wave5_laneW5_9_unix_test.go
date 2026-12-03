//go:build darwin || linux

package subtitle

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"binggantv/internal/winproc"
)

func TestPunctuationCLISucceedsWhenBackgroundDescendantHoldsStdout(t *testing.T) {
	modelDir := t.TempDir()
	modelFixture(t, modelDir, punctuationModelDirectory, "model.int8.onnx", "bpe.vocab")

	pidFile := filepath.Join(t.TempDir(), "descendant.pid")
	cli := filepath.Join(t.TempDir(), punctuationCLIName)
	script := "#!/bin/sh\n" +
		"sleep 30 &\n" +
		"echo $! > \"$KANKAN_TEST_DESCENDANT_PID_FILE\"\n" +
		"echo \"Hello there!\"\n" +
		"exit 0\n"
	if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KANKAN_TEST_DESCENDANT_PID_FILE", pidFile)

	r := NewPunctuationRestorer(modelDir, cli)
	start := time.Now()
	got := r.Restore(t.Context(), "hello there", true)
	elapsed := time.Since(start)

	if got != "Hello there!" {
		t.Fatalf("Restore returned %q, want CLI output %q (elapsed=%v, cliFailures=%d)", got, "Hello there!", elapsed, r.cliFailures)
	}
	if r.cliFailures != 0 {
		t.Fatalf("cliFailures = %d, want 0", r.cliFailures)
	}
	if elapsed >= commandWaitDelay {
		t.Fatalf("Restore took %v, expected immediate group teardown well before WaitDelay (%v)", elapsed, commandWaitDelay)
	}

	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read descendant pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid descendant pid %q: %v", rawPID, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for processRunning(t, pid) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if processRunning(t, pid) {
		t.Fatalf("background descendant pid %d is still alive after helper exit", pid)
	}
}

// TestCapturedStdoutTearsDownGroupBeforeReapingHelper pins the captured-stdout
// path to the owned process-group teardown. Before that routing, collect
// reaped the helper through Wait and only then signaled its process group, so a
// recycled PID could be killed.
func TestCapturedStdoutTearsDownGroupBeforeReapingHelper(t *testing.T) {
	origStart := startInProcessGroupFn
	t.Cleanup(func() { startInProcessGroupFn = origStart })

	var teardownCalls atomic.Int32
	startInProcessGroupFn = func(cmd *exec.Cmd, beforeStart func(int)) (int, func(func()) error, error) {
		pgid, waitFn, err := origStart(cmd, beforeStart)
		if err != nil || waitFn == nil {
			return pgid, waitFn, err
		}
		return pgid, func(beforeReap func()) error {
			teardownCalls.Add(1)
			return waitFn(beforeReap)
		}, nil
	}

	pidFile := filepath.Join(t.TempDir(), "descendant.pid")
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `sleep 30 & echo $! > "$1"; echo "captured"; exit 0`, "sh", pidFile)
	configureSubprocess(cmd)
	capture, err := startCapturedStdout(cmd)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	out, err := io.ReadAll(capture)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("read captured stdout: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != "captured" {
		t.Fatalf("captured stdout = %q, want %q", got, "captured")
	}
	if elapsed >= subprocessDrainTimeout {
		t.Fatalf("captured stdout drained only after %v; the descendant holding stdout was not torn down before the helper was reaped", elapsed)
	}
	if err := capture.finish(); err != nil {
		t.Fatalf("helper wait error: %v", err)
	}
	if teardownCalls.Load() == 0 {
		t.Fatal("captured stdout reaped the helper without the pre-reap process-group teardown")
	}

	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read descendant pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid descendant pid %q: %v", rawPID, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for processRunning(t, pid) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if processRunning(t, pid) {
		t.Fatalf("background descendant pid %d survived the captured-stdout teardown", pid)
	}
}

// TestSubprocessCancelNeverSignalsReapedProcessGroup covers the os/exec race
// where the context watcher invokes cmd.Cancel after Wait has reaped the group
// leader. Cancel must report os.ErrProcessDone without signaling -pid; while
// the helper is still live it must still tear down the whole group.
func TestSubprocessCancelNeverSignalsReapedProcessGroup(t *testing.T) {
	origSignal := signalProcessGroup
	t.Cleanup(func() { signalProcessGroup = origSignal })

	var signaled, signaledPID atomic.Int32
	signalProcessGroup = func(pid int, sig syscall.Signal) error {
		signaled.Add(1)
		signaledPID.Store(int32(pid))
		return syscall.Kill(-pid, sig)
	}

	t.Run("after-reap", func(t *testing.T) {
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 0")
		configureSubprocess(cmd)
		release, err := startSubprocess(cmd)
		if err != nil {
			t.Fatal(err)
		}
		if err := waitSubprocess(cmd, release); err != nil {
			t.Fatalf("waitSubprocess = %v", err)
		}
		before := signaled.Load()
		if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
			t.Fatalf("Cancel after reap = %v, want os.ErrProcessDone", err)
		}
		if got := signaled.Load(); got != before {
			t.Fatalf("Cancel signaled the process group %d times after Wait reaped the leader", got-before)
		}
	})

	t.Run("while-running", func(t *testing.T) {
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "sleep 30")
		configureSubprocess(cmd)
		release, err := startSubprocess(cmd)
		if err != nil {
			t.Fatal(err)
		}
		before := signaled.Load()
		if err := cmd.Cancel(); err != nil {
			t.Fatalf("Cancel while running = %v", err)
		}
		if got := signaled.Load(); got != before+1 {
			t.Fatalf("Cancel while running signaled the group %d times, want 1", got-before)
		}
		// The process group is anchored by the separate owner, never by the
		// helper's own PID, so the group signal must carry the owner's PGID.
		guardAny, ok := subprocessGuards.Load(cmd)
		if !ok {
			t.Fatal("subprocess guard missing before reap")
		}
		guard := guardAny.(*subprocessGuard)
		guard.mu.Lock()
		wantPGID := guard.pgid
		guard.mu.Unlock()
		if wantPGID <= 0 || int(signaledPID.Load()) != wantPGID {
			t.Fatalf("Cancel signaled process group %d, want owner pgid %d", signaledPID.Load(), wantPGID)
		}
		if wantPGID == cmd.Process.Pid {
			t.Fatalf("owner pgid %d equals the helper pid; the group is not anchored", wantPGID)
		}
		if err := waitSubprocess(cmd, release); err == nil {
			t.Fatal("waitSubprocess after cancellation = nil, want a killed-process error")
		}
	})
}

// TestSubprocessForcedFallbackCancellationKillsDescendants verifies Finding 4:
//  1. When exit observation is unavailable and startInProcessGroupFn uses a
//     separate process-group owner, canceling while waitSubprocess is blocked
//     terminates both the live helper and its descendants immediately (well
//     before WaitDelay) while still refusing to signal the PGID after reap.
//  2. Even if a fallback path flips reaping before cmd.Wait blocks on a live
//     helper, Cancel calls cmd.Process.Kill() immediately instead of returning
//     os.ErrProcessDone and stalling until WaitDelay, without signaling -pgid.
func TestSubprocessForcedFallbackCancellationKillsDescendants(t *testing.T) {
	t.Run("owned-group-fallback-kills-descendants-and-guards-reap", func(t *testing.T) {
		origStart := startInProcessGroupFn
		origSignal := signalProcessGroup
		t.Cleanup(func() {
			startInProcessGroupFn = origStart
			signalProcessGroup = origSignal
		})

		startInProcessGroupFn = winproc.StartInOwnedProcessGroup
		var signaled atomic.Int32
		signalProcessGroup = func(pid int, sig syscall.Signal) error {
			signaled.Add(1)
			return syscall.Kill(-pid, sig)
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		pidFile := filepath.Join(t.TempDir(), "descendant.pid")
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `sleep 30 & echo $! > "$1"; sleep 30`, "sh", pidFile)
		configureSubprocess(cmd)
		cmd.WaitDelay = 5 * time.Second

		release, err := startSubprocess(cmd)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- waitSubprocess(cmd, release)
		}()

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
		waitErr := <-done
		elapsed := time.Since(cancelStart)
		if waitErr == nil {
			t.Fatal("waitSubprocess after forced-fallback cancellation = nil, want error")
		}
		if elapsed >= cmd.WaitDelay {
			t.Fatalf("forced-fallback cancellation took %v, want immediate termination well before WaitDelay (%v)", elapsed, cmd.WaitDelay)
		}

		deadline := time.Now().Add(2 * time.Second)
		for processRunning(t, descPID) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if processRunning(t, descPID) {
			_ = syscall.Kill(descPID, syscall.SIGKILL)
			t.Fatalf("background descendant pid %d survived forced-fallback cancellation", descPID)
		}

		// After the separate group owner has been reaped, Cancel must report
		// os.ErrProcessDone without signaling the group again.
		before := signaled.Load()
		if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
			t.Fatalf("Cancel after owned-group reap = %v, want os.ErrProcessDone", err)
		}
		if got := signaled.Load(); got != before {
			t.Fatalf("Cancel signaled the process group %d times after owner reap, want 0", got-before)
		}
	})

	t.Run("reaping-while-live-uses-process-kill-without-signaling-group", func(t *testing.T) {
		origStart := startInProcessGroupFn
		origSignal := signalProcessGroup
		t.Cleanup(func() {
			startInProcessGroupFn = origStart
			signalProcessGroup = origSignal
		})

		reapMarked := make(chan struct{})
		startInProcessGroupFn = func(cmd *exec.Cmd, beforeStart func(int)) (int, func(func()) error, error) {
			pgid, waitFn, err := origStart(cmd, beforeStart)
			if err != nil || waitFn == nil {
				return pgid, waitFn, err
			}
			return pgid, func(beforeReap func()) error {
				// Model the fallback ordering in which the reaping token is
				// published while the helper is still live: Cancel must then kill
				// only the direct helper and never signal the group ID.
				if beforeReap != nil {
					beforeReap()
				}
				close(reapMarked)
				return waitFn(nil)
			}, nil
		}
		var groupSignals atomic.Int32
		signalProcessGroup = func(pid int, sig syscall.Signal) error {
			groupSignals.Add(1)
			return syscall.Kill(-pid, sig)
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "sleep 30")
		configureSubprocess(cmd)
		cmd.WaitDelay = 5 * time.Second

		release, err := startSubprocess(cmd)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- waitSubprocess(cmd, release)
		}()

		<-reapMarked
		cancelStart := time.Now()
		cancel()
		waitErr := <-done
		elapsed := time.Since(cancelStart)
		if waitErr == nil {
			t.Fatal("waitSubprocess after live-reaping cancellation = nil, want error")
		}
		if elapsed >= cmd.WaitDelay {
			t.Fatalf("Cancel during reaping stalled for %v (WaitDelay=%v), expected immediate cmd.Process.Kill()", elapsed, cmd.WaitDelay)
		}
		if got := groupSignals.Load(); got != 0 {
			t.Fatalf("Cancel signaled -pgid %d times while reaping=true, want 0", got)
		}
	})
}

// processRunning reports whether pid is still a live process. A container
// without an init reaper leaves a killed child as a zombie, which still
// accepts signal 0 forever; the kernel process state distinguishes the two.
// If ps fails to inspect the process while kill(pid, 0) still observes it,
// fail the test rather than misreporting a live descendant as gone.
func processRunning(t *testing.T, pid int) bool {
	t.Helper()
	if pid <= 0 || !winproc.ProcessIsAlive(pid) {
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
