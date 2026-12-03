//go:build unix

package winproc

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"
)

// exec.Cmd.Start checks Done twice before starting its watcher. Cancel as
// soon as the watcher asks for Done so it can run during startup cleanup.
type cancelOnWatchContext struct {
	context.Context
	cancel context.CancelFunc
	calls  atomic.Int32
}

func (ctx *cancelOnWatchContext) Done() <-chan struct{} {
	if ctx.calls.Add(1) == 3 {
		ctx.cancel()
	}
	return ctx.Context.Done()
}

func TestStartInProcessGroupRestoresStdioBeforeCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := exec.CommandContext(&cancelOnWatchContext{Context: ctx, cancel: cancel}, "/bin/sleep", "30")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	type outputWriters struct{ stdout, stderr io.Writer }
	seen := make(chan outputWriters, 1)
	kill := cmd.Cancel
	cmd.Cancel = func() error {
		seen <- outputWriters{cmd.Stdout, cmd.Stderr}
		return kill()
	}

	_, wait, err := StartInProcessGroup(cmd, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := wait(nil); err == nil {
		t.Fatal("wait succeeded after cancellation")
	}
	select {
	case writers := <-seen:
		if writers.stdout != &stdout || writers.stderr != &stderr {
			t.Errorf("Cancel observed temporary stdio writers: %+v", writers)
		}
	default:
		t.Fatal("Cancel was not called")
	}
}

func TestRunInProcessGroupCallsCustomCancelAndKillsGroupOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sleep", "30")
	var calls atomic.Int32
	cmd.Cancel = func() error {
		calls.Add(1)
		return nil
	}
	wait, kill := waitForGroupLeaderExitFn, killProcessGroupFn
	t.Cleanup(func() {
		waitForGroupLeaderExitFn, killProcessGroupFn = wait, kill
	})
	waitForGroupLeaderExitFn = func(int) bool {
		cancel()
		return false
	}
	var kills atomic.Int32
	killProcessGroupFn = func(pgid int) error {
		kills.Add(1)
		return kill(pgid)
	}

	if err := RunInProcessGroup(cmd); err == nil {
		t.Fatal("RunInProcessGroup succeeded after cancellation")
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("custom Cancel called %d times, want 1", got)
	}
	if got := kills.Load(); got != 1 {
		t.Errorf("group signaled %d times, want 1", got)
	}
}

func TestGroupPipesWaitPrefersCompletedCopies(t *testing.T) {
	pipes := make(groupPipes, 2)
	done := make(chan error, len(pipes))
	for range 100 {
		done <- nil
		done <- nil
		if err := pipes.wait(done, time.Nanosecond); err != nil {
			t.Fatalf("wait with both copies already completed = %v, want nil", err)
		}
	}
}
