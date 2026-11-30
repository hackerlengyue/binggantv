//go:build unix

package subtitle

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func asrCommandContext(ctx context.Context, bin string, args []string) (*exec.Cmd, error) {
	return exec.CommandContext(ctx, bin, args...), nil
}

// startSubprocess starts cmd. Unix children join the process group configured by
// configureSubprocess, whose SIGKILL covers descendants, so no extra handle has
// to be released when the process exits.
func startSubprocess(cmd *exec.Cmd) (func(), error) {
	if cmd == nil {
		return nil, errors.New("nil subprocess")
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func() {}, nil
}

// killSubprocessDescendants terminates every process the helper left behind in
// its process group after it exited. configureSubprocess puts each helper in
// its own group, so the direct child reaped by Wait is unaffected and only its
// descendants receive the signal. A helper that already had its group killed by
// Cancel just yields ESRCH, which is ignored.
func killSubprocessDescendants(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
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
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == nil {
			return nil
		}
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return cmd.Process.Kill()
	}
}
