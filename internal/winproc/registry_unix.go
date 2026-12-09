//go:build unix

package winproc

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// ConfigureMediaProcess configures a Unix media subprocess with a bounded pipe
// wait delay and its own process group.
func ConfigureMediaProcess(cmd *exec.Cmd, waitDelay time.Duration) {
	if cmd == nil {
		return
	}
	cmd.WaitDelay = waitDelay
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// ProcessGroupRegistry coordinates cmd.Cancel with pre-reap process-group
// teardown across started subprocesses so a late Cancel after Wait never
// signals a recycled process-group ID.
type ProcessGroupRegistry struct {
	guards sync.Map // *exec.Cmd -> *processGroupGuard
}

type processGroupGuard struct {
	mu      sync.Mutex
	pgid    int
	reaping bool
	waitFn  func(beforeReap func()) error
}

// Start starts cmd using startFn (for example StartInProcessGroup or
// StartInSupervisedProcessGroup), recording its owner-anchored PGID and
// pre-reap wait hook in the registry.
func (r *ProcessGroupRegistry) Start(
	cmd *exec.Cmd,
	startFn func(*exec.Cmd, func(ownerPGID int)) (int, func(beforeReap func()) error, error),
) (func(), error) {
	if cmd == nil {
		return nil, errors.New("nil subprocess")
	}
	g := &processGroupGuard{}
	r.guards.Store(cmd, g)
	pgid, waitFn, err := startFn(cmd, func(ownerPGID int) {
		g.mu.Lock()
		g.pgid = ownerPGID
		g.mu.Unlock()
	})
	if err != nil {
		r.guards.Delete(cmd)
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

// Wait tears down cmd's owned process group and publishes the reaping flag
// immediately before the group owner is reaped so a late cmd.Cancel can never
// signal -pgid after reap.
func (r *ProcessGroupRegistry) Wait(
	cmd *exec.Cmd,
	release func(),
	fallbackWaitFn func(*exec.Cmd, func()) error,
) error {
	if release != nil {
		defer release()
	}
	if cmd == nil {
		return WaitInProcessGroup(cmd)
	}
	var waitFn func(beforeReap func()) error
	if entry, ok := r.guards.Load(cmd); ok {
		g := entry.(*processGroupGuard)
		g.mu.Lock()
		waitFn = g.waitFn
		g.mu.Unlock()
	}
	beginReap := func() {
		if entry, ok := r.guards.Load(cmd); ok {
			g := entry.(*processGroupGuard)
			g.mu.Lock()
			g.reaping = true
			g.mu.Unlock()
		}
	}
	var err error
	if waitFn != nil {
		err = waitFn(beginReap)
	} else if fallbackWaitFn != nil {
		err = fallbackWaitFn(cmd, beginReap)
	} else {
		err = WaitInProcessGroup(cmd)
	}
	r.guards.Delete(cmd)
	return err
}

// Configure prepares cmd for process-group execution and installs a guarded
// Cancel hook that signals the owned PGID only while unreaped, falling back to
// cmd.Process.Kill otherwise.
func (r *ProcessGroupRegistry) Configure(
	cmd *exec.Cmd,
	waitDelay time.Duration,
	preservePositiveWaitDelay bool,
	signalFn func(pgid int, sig syscall.Signal) error,
) {
	if cmd == nil {
		return
	}
	if !preservePositiveWaitDelay || cmd.WaitDelay <= 0 {
		cmd.WaitDelay = waitDelay
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.SysProcAttr.Pgid = 0
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return nil
		}
		entry, ok := r.guards.Load(cmd)
		if !ok {
			return cmd.Process.Kill()
		}
		g := entry.(*processGroupGuard)
		g.mu.Lock()
		if g.reaping {
			g.mu.Unlock()
			return cmd.Process.Kill()
		}
		pgid := g.pgid
		if pgid <= 0 {
			pgid = cmd.Process.Pid
		}
		err := signalFn(pgid, syscall.SIGKILL)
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

// OwnedPGID returns the registered process-group ID for cmd while guarded.
func (r *ProcessGroupRegistry) OwnedPGID(cmd *exec.Cmd) (int, bool) {
	entry, ok := r.guards.Load(cmd)
	if !ok {
		return 0, false
	}
	g := entry.(*processGroupGuard)
	g.mu.Lock()
	pgid := g.pgid
	g.mu.Unlock()
	return pgid, true
}
