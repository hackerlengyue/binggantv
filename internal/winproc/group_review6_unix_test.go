//go:build unix

package winproc

import (
	"context"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
)

// Finding 6 (P2): RunInProcessGroup must invoke the caller's Cancel callback
// before forced group teardown and preserve os.ErrProcessDone when the helper
// already exited 0, rather than converting os.ErrProcessDone into nil and
// making cmd.Wait return context.Canceled.
func TestRunInProcessGroupCancelPreservesErrProcessDoneAndOrder(t *testing.T) {
	t.Run("preserves os.ErrProcessDone after observed clean exit", func(t *testing.T) {
		origWait, origKill := waitForGroupLeaderExitFn, killProcessGroupFn
		t.Cleanup(func() {
			waitForGroupLeaderExitFn, killProcessGroupFn = origWait, origKill
		})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "sleep 30 >/dev/null 2>&1 & exit 0")
		cancelRan := make(chan struct{})
		var cancelCalls atomic.Int32
		cmd.Cancel = func() error {
			if cancelCalls.Add(1) == 1 {
				close(cancelRan)
			}
			return os.ErrProcessDone
		}

		// Cancel after the direct helper's exit has been observed and wait
		// for os/exec's watcher to invoke cmd.Cancel before cmd.Wait reaps it.
		var groupKills atomic.Int32
		killProcessGroupFn = func(pgid int) error {
			groupKills.Add(1)
			return origKill(pgid)
		}
		waitForGroupLeaderExitFn = func(pid int) bool {
			ok := origWait(pid)
			if ok {
				cancel()
				<-cancelRan
			}
			return ok
		}

		err := RunInProcessGroup(cmd)
		if err != nil {
			t.Fatalf("RunInProcessGroup = %v, want nil (os.ErrProcessDone must preserve clean exit)", err)
		}
		if got := cancelCalls.Load(); got != 1 {
			t.Errorf("caller Cancel calls = %d, want 1", got)
		}
		if got := groupKills.Load(); got != 1 {
			t.Errorf("group kills = %d, want 1", got)
		}
	})

	t.Run("invokes caller Cancel before forced group kill", func(t *testing.T) {
		origWait, origKill := waitForGroupLeaderExitFn, killProcessGroupFn
		t.Cleanup(func() {
			waitForGroupLeaderExitFn, killProcessGroupFn = origWait, origKill
		})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		cmd := exec.CommandContext(ctx, "/bin/sleep", "30")
		var seq atomic.Int32
		var cancelOrder, killOrder atomic.Int32
		cmd.Cancel = func() error {
			cancelOrder.Store(seq.Add(1))
			return nil
		}
		waitForGroupLeaderExitFn = func(int) bool {
			cancel()
			return false
		}
		killProcessGroupFn = func(pgid int) error {
			killOrder.CompareAndSwap(0, seq.Add(1))
			return origKill(pgid)
		}

		if err := RunInProcessGroup(cmd); err == nil {
			t.Fatal("RunInProcessGroup = nil after cancel, want error")
		}
		cOrd, kOrd := cancelOrder.Load(), killOrder.Load()
		if cOrd == 0 || kOrd == 0 || cOrd >= kOrd {
			t.Fatalf("call order: caller Cancel=%d, group kill=%d; want caller Cancel before group kill", cOrd, kOrd)
		}
	})
}
