//go:build unix

package preview

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func configureSubprocess(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.WaitDelay = subprocessWaitDelay
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	// exec.Start only returns after the child has run its pre-exec setup, so
	// by the time Cancel can observe cmd.Process.Pid the new process group
	// already exists and kill(-pid) cannot race setpgid. An ESRCH therefore
	// genuinely means the group is gone, not that it was never created.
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
