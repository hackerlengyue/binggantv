//go:build unix

package scan

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// scanSubprocessWaitDelay bounds how long Wait keeps draining output pipes after the
// process group has been killed, so a stuck grandchild cannot hold a scan worker.
const scanSubprocessWaitDelay = 3 * time.Second

// configureScanSubprocess runs the FFprobe scan child in its own process group and kills
// the whole group on cancellation, so probe helpers it spawned cannot survive the scan.
func configureScanSubprocess(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.WaitDelay = scanSubprocessWaitDelay
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	// exec.Start only returns after the child has run its pre-exec setup, so by the
	// time Cancel can observe cmd.Process.Pid the new process group already exists
	// and kill(-pid) cannot race setpgid. An ESRCH therefore genuinely means the
	// group is gone, not that it was never created.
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
