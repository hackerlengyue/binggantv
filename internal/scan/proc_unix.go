//go:build unix

package scan

import (
	"os/exec"
	"syscall"
	"time"
)

// scanSubprocessWaitDelay bounds how long Wait keeps draining output pipes after the
// process group has been killed, so a stuck grandchild cannot hold a scan worker.
const scanSubprocessWaitDelay = 3 * time.Second

// configureScanSubprocess configures the FFprobe scan child for execution via
// winproc.RunInProcessGroup, which anchors a dedicated unreaped owner process
// group on Unix and installs the owned-PGID cancellation hook.
func configureScanSubprocess(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.WaitDelay = scanSubprocessWaitDelay
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}
