//go:build unix

package winproc

import (
	"os/exec"
	"syscall"
)

// RunInProcessGroup runs a media helper in the private process group set up by
// the caller. Stop descendants before joining output pipes when the OS can
// observe the group leader's exit without reaping it.
func RunInProcessGroup(cmd *exec.Cmd) error {
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid || cmd.SysProcAttr.Pgid != 0 {
		return cmd.Run()
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	pid := cmd.Process.Pid
	if waitForGroupLeaderExit(pid) {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		return cmd.Wait()
	}
	err := cmd.Wait()
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	return err
}

// ProcessIsAlive reports whether pid may still be running.
func ProcessIsAlive(pid int) bool {
	return pid > 0 && syscall.Kill(pid, 0) != syscall.ESRCH
}
