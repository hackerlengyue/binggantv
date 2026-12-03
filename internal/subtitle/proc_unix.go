//go:build unix

package subtitle

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"

	"binggantv/internal/winproc"
)

func asrCommandContext(ctx context.Context, bin string, args []string) (*exec.Cmd, error) {
	return exec.CommandContext(ctx, bin, args...), nil
}

// subprocessGuard coordinates cmd.Cancel with the reaper. os/exec may invoke
// Cancel after Wait has already reaped the group leader, and a raw SIGKILL to
// -pid at that point could reach a recycled process group. Cancel therefore
// signals the group only while reaping has not begun; waitSubprocess flips the
// flag through WaitInProcessGroupBeforeWait, immediately before cmd.Wait reaps
// the leader.
type subprocessGuard struct {
	mu      sync.Mutex
	pgid    int
	reaping bool
	waitFn  func(beforeReap func()) error
}

var (
	subprocessGuards sync.Map // *exec.Cmd -> *subprocessGuard

	// signalProcessGroup sends a signal to the helper's process group. It is a
	// variable so tests can observe signals relative to reaping.
	signalProcessGroup = func(pid int, sig syscall.Signal) error { return syscall.Kill(-pid, sig) }

	// startInProcessGroupFn starts cmd in its private process group, anchored
	// by a separate unreaped owner process on Unix.
	startInProcessGroupFn = winproc.StartInProcessGroup

	// waitInProcessGroupFn is the pre-reap process-group teardown this package
	// relies on; tests replace it to prove the captured-stdout path uses it.
	waitInProcessGroupFn = winproc.WaitInProcessGroupBeforeWait
)

func unregisterSubprocessGuard(cmd *exec.Cmd) {
	subprocessGuards.Delete(cmd)
}

func beginSubprocessReap(cmd *exec.Cmd) {
	guard, ok := subprocessGuards.Load(cmd)
	if !ok {
		return
	}
	g := guard.(*subprocessGuard)
	g.mu.Lock()
	g.reaping = true
	g.mu.Unlock()
}

// startSubprocess starts cmd. Unix children join the process group configured by
// configureSubprocess, whose SIGKILL covers descendants, so no extra handle has
// to be released when the process exits. StartInProcessGroup always anchors that
// group with a separate unreaped owner on Unix, so cancellation and teardown can
// kill descendants safely even when runtime exit observation fails, and a start
// that cannot establish the owner fails instead of running ungrouped.
func startSubprocess(cmd *exec.Cmd) (func(), error) {
	if cmd == nil {
		return nil, errors.New("nil subprocess")
	}
	g := &subprocessGuard{}
	subprocessGuards.Store(cmd, g)
	pgid, waitFn, err := startInProcessGroupFn(cmd, func(ownerPGID int) {
		g.mu.Lock()
		g.pgid = ownerPGID
		g.mu.Unlock()
	})
	if err != nil {
		subprocessGuards.Delete(cmd)
		return nil, err
	}
	g.mu.Lock()
	if g.pgid == 0 {
		g.pgid = pgid
	}
	g.waitFn = waitFn
	g.mu.Unlock()
	return func() {}, nil
}

// waitSubprocess stops descendants in cmd's private process group as soon as
// the direct helper exits (while the group ID is still unreaped) and before
// cmd.Wait joins os/exec pipe copiers. The reaping token is published
// immediately before the group ID is reaped so a concurrent cmd.Cancel can no
// longer signal -pgid.
func waitSubprocess(cmd *exec.Cmd, release func()) error {
	if release != nil {
		defer release()
	}
	if cmd == nil {
		return winproc.WaitInProcessGroup(cmd)
	}
	var waitFn func(beforeReap func()) error
	if guard, ok := subprocessGuards.Load(cmd); ok {
		g := guard.(*subprocessGuard)
		g.mu.Lock()
		waitFn = g.waitFn
		g.mu.Unlock()
	}
	var err error
	if waitFn != nil {
		err = waitFn(func() { beginSubprocessReap(cmd) })
	} else {
		err = waitInProcessGroupFn(cmd, func() { beginSubprocessReap(cmd) })
	}
	unregisterSubprocessGuard(cmd)
	return err
}

func configureSubprocess(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.WaitDelay = commandWaitDelay
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return nil
		}
		// The guard is registered right before Start and removed once the
		// leader (or separate group owner) is reaped. Its absence means the
		// command either was never started or reaping has completed, so a group
		// signal could hit a recycled process-group ID; kill only the direct
		// helper through os.Process, which reports os.ErrProcessDone after reap.
		guard, ok := subprocessGuards.Load(cmd)
		if !ok {
			return cmd.Process.Kill()
		}
		g := guard.(*subprocessGuard)
		g.mu.Lock()
		if g.reaping {
			// The group ID is being or has been reaped; never signal -pgid
			// here. cmd.Process.Kill() is synchronized with os.Process.Wait(),
			// so it immediately terminates a live helper in any fallback path
			// and reports os.ErrProcessDone once the helper has been reaped.
			g.mu.Unlock()
			return cmd.Process.Kill()
		}
		pgid := g.pgid
		if pgid <= 0 {
			pgid = cmd.Process.Pid
		}
		err := signalProcessGroup(pgid, syscall.SIGKILL)
		g.mu.Unlock()
		if err == nil {
			return nil
		}
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return cmd.Process.Kill()
	}
}
