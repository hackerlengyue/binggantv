//go:build unix

package player

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func configureFFmpegProcess(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.WaitDelay <= 0 {
		cmd.WaitDelay = ffmpegWaitDelay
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
