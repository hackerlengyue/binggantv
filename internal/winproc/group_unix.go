//go:build unix

package winproc

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
)

var (
	// waitForGroupLeaderExitFn observes the direct helper's exit without reaping it. It is
	// only a timing aid: process-group ownership is pinned by an unreaped owner process and
	// never depends on this observer succeeding after startup.
	waitForGroupLeaderExitFn = waitForGroupLeaderExit
	killProcessGroupFn       = func(pid int) error { return syscall.Kill(-pid, syscall.SIGKILL) }
	startGroupOwnerFn        = startProcessGroupOwner
)

// startProcessGroupOwner launches a lightweight process-group leader that
// blocks on a pipe until the caller closes pw. Once the target command has
// joined this process group (Setpgid: true, Pgid: owner.Process.Pid), closing
// pw lets the owner exit and remain an unreaped zombie owned by this process.
// Because owner.Process.Pid cannot be recycled until owner.Wait() runs, both
// cancellation and post-exit teardown can safely signal -owner.Process.Pid
// even while or after cmd.Wait() reaps cmd.Process.Pid.
func startProcessGroupOwner() (*exec.Cmd, *os.File, error) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	owner := exec.Command("/bin/sh", "-c", "read _")
	owner.Stdin = pr
	owner.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := owner.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, nil, err
	}
	_ = pr.Close()
	return owner, pw, nil
}

var errGroupOwnerUnavailable = errors.New("process group owner unavailable")

// StartInProcessGroup starts cmd in a private process group and returns the
// group's PGID plus a required wait function. A separate owner process
// anchors the group: its PID is the PGID, stays unreaped until the direct
// helper has exited and the remaining group has been killed, and therefore
// keeps the PGID from being recycled even when exit observation fails at
// runtime. If that owner cannot be established the start fails instead of
// running the command outside a killable group. If beforeStart is non-nil it
// is called with the owner's PGID before cmd.Start so cancellation callbacks
// know the PGID before os/exec begins watching ctx.
func StartInProcessGroup(cmd *exec.Cmd, beforeStart func(pgid int)) (int, func(beforeReap func()) error, error) {
	return StartInOwnedProcessGroup(cmd, beforeStart)
}

// StartInOwnedProcessGroup starts cmd inside a private process group anchored
// by a separate owner process whose PID stays unreaped until after cmd.Wait
// finishes and the group has been killed.
func StartInOwnedProcessGroup(cmd *exec.Cmd, beforeStart func(pgid int)) (int, func(beforeReap func()) error, error) {
	return startInOwnedProcessGroup(cmd, beforeStart, killProcessGroupFn)
}

func startInOwnedProcessGroup(cmd *exec.Cmd, beforeStart func(pgid int), killGroup func(int) error) (int, func(beforeReap func()) error, error) {
	if cmd == nil {
		return 0, nil, errors.New("nil subprocess")
	}
	originalAttr := cmd.SysProcAttr
	var attr syscall.SysProcAttr
	if originalAttr != nil {
		attr = *originalAttr
	}
	switch {
	case attr.Pgid != 0:
		return 0, nil, errors.New("private process group requires SysProcAttr.Pgid to be zero")
	case attr.Setsid || attr.Foreground || attr.Setctty:
		return 0, nil, errors.New("private process group is incompatible with SysProcAttr.Setsid, Foreground or Setctty")
	}
	owner, pw, err := startGroupOwnerFn()
	if err != nil {
		return 0, nil, errors.Join(errGroupOwnerUnavailable, err)
	}
	ownerPID := owner.Process.Pid
	attr.Setpgid = true
	attr.Pgid = ownerPID
	cmd.SysProcAttr = &attr
	if beforeStart != nil {
		beforeStart(ownerPID)
	}
	pipes, err := startGroupCommand(cmd)
	if err != nil {
		cmd.SysProcAttr = originalAttr
		_ = pw.Close()
		_ = killGroup(ownerPID)
		_ = owner.Wait()
		return 0, nil, err
	}
	// cmd has joined ownerPID's process group. Closing pw lets owner exit and
	// stay an unreaped zombie pinning ownerPID until waitFn reaps it.
	_ = pw.Close()
	copies := pipes.copy()
	var once sync.Once
	var waitErr error
	waitFn := func(beforeReap func()) error {
		once.Do(func() {
			observed := waitForGroupLeaderExitFn(cmd.Process.Pid)
			if observed {
				_ = killGroup(ownerPID)
			}
			// Our pipe copiers run independently of cmd.Wait. On the fallback
			// path, the unreaped owner still pins the PGID after cmd.Wait reaps
			// the helper, so we can close inherited pipes by killing the group.
			waitErr = cmd.Wait()
			if !observed {
				_ = killGroup(ownerPID)
			}
			if copyErr := pipes.wait(copies, cmd.WaitDelay); waitErr == nil {
				waitErr = copyErr
			}
			// Keep cancellation on the owned PGID until group teardown is done.
			if beforeReap != nil {
				beforeReap()
			}
			_ = owner.Wait()
		})
		return waitErr
	}
	return ownerPID, waitFn, nil
}

// RunInProcessGroup runs a media helper in a private process group. The group
// is always anchored by a separate unreaped owner so
// cancellation and teardown can kill descendants safely without risking a
// recycled PID, and so group ownership never depends on a runtime exit
// observer. If that owner cannot be established, the helper is not started.
func RunInProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil {
		return errors.New("nil subprocess")
	}
	var mu sync.Mutex
	var ownerPGID int
	var killed, reaping bool
	killGroup := func(pgid int) error {
		mu.Lock()
		defer mu.Unlock()
		if reaping {
			return os.ErrProcessDone
		}
		if killed {
			return nil
		}
		err := killProcessGroupFn(pgid)
		killed = err == nil || errors.Is(err, syscall.ESRCH)
		return err
	}
	origCancel := cmd.Cancel
	if origCancel != nil {
		cmd.Cancel = func() error {
			if cmd.Process == nil || cmd.Process.Pid <= 0 {
				return nil
			}
			cancelErr := origCancel()
			if errors.Is(cancelErr, os.ErrProcessDone) {
				return cancelErr
			}
			groupErr := killGroup(ownerPGID)
			if errors.Is(groupErr, os.ErrProcessDone) {
				if cancelErr != nil {
					return cancelErr
				}
				return cmd.Process.Kill()
			}
			if groupErr != nil && !errors.Is(groupErr, syscall.ESRCH) {
				// Keep the direct-child fallback if group signaling fails.
				if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
					return errors.Join(cancelErr, err)
				}
			}
			return cancelErr
		}
	}
	_, waitFn, err := startInOwnedProcessGroup(cmd, func(pgid int) {
		ownerPGID = pgid
	}, killGroup)
	if err != nil {
		cmd.Cancel = origCancel
		return err
	}
	return waitFn(func() {
		mu.Lock()
		reaping = true
		mu.Unlock()
	})
}

// WaitInProcessGroup stops descendants in cmd's private process group once the
// group leader exits (while pid is still unreaped and cannot be recycled),
// before cmd.Wait joins os/exec pipe copiers and reaps the child. If leader
// exit cannot be observed without reaping, it falls back to cmd.Wait without
// signaling a reaped PID. Commands started through StartInProcessGroup never
// reach that fallback: they carry an unreaped owner as their PGID and their
// wait function tears the group down itself. Callers that start a grouped
// command directly should prefer StartInProcessGroup, which guarantees that
// ownership at start time.
func WaitInProcessGroup(cmd *exec.Cmd) error {
	return WaitInProcessGroupBeforeWait(cmd, nil)
}

// WaitInProcessGroupBeforeWait is WaitInProcessGroup with beforeWait invoked
// after the process-group teardown and immediately before cmd.Wait reaps the
// leader. A caller whose cancellation callback signals the process group uses
// it to close the window in which os/exec could cancel after the leader was
// reaped and signal a recycled process-group ID.
func WaitInProcessGroupBeforeWait(cmd *exec.Cmd, beforeWait func()) error {
	if cmd == nil {
		return errors.New("nil subprocess")
	}
	// Wait already reaped the leader. Observing or signaling the process group
	// now could reach a recycled PID, so report the duplicate call through
	// cmd.Wait without touching the group.
	if cmd.ProcessState != nil {
		return cmd.Wait()
	}
	if cmd.Process != nil && cmd.Process.Pid > 0 &&
		cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid && cmd.SysProcAttr.Pgid == 0 {
		pid := cmd.Process.Pid
		if waitForGroupLeaderExitFn(pid) {
			_ = killProcessGroupFn(pid)
		}
	}
	if beforeWait != nil {
		beforeWait()
	}
	return cmd.Wait()
}

// ProcessIsAlive reports whether pid may still be running.
func ProcessIsAlive(pid int) bool {
	return pid > 0 && syscall.Kill(pid, 0) != syscall.ESRCH
}
