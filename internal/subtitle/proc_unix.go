//go:build unix

package subtitle

import (
	"context"
	"os/exec"
	"syscall"

	"binggantv/internal/winproc"
)

func asrCommandContext(ctx context.Context, bin string, args []string) (*exec.Cmd, error) {
	return exec.CommandContext(ctx, bin, args...), nil
}

var (
	subprocessGroups winproc.ProcessGroupRegistry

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

func startSubprocess(cmd *exec.Cmd) (func(), error) {
	return subprocessGroups.Start(cmd, startInProcessGroupFn)
}

func waitSubprocess(cmd *exec.Cmd, release func()) error {
	return subprocessGroups.Wait(cmd, release, waitInProcessGroupFn)
}

func configureSubprocess(cmd *exec.Cmd) {
	subprocessGroups.Configure(cmd, commandWaitDelay, false, func(pgid int, sig syscall.Signal) error {
		return signalProcessGroup(pgid, sig)
	})
}
