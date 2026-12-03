//go:build unix

package preview

import (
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
	// Leave cmd.Cancel untouched so winproc.RunInProcessGroup handles
	// owned-PGID cancellation without chaining a raw kill(-cmd.Process.Pid)
	// callback that could target a recycled direct-child PID after reap.
}
