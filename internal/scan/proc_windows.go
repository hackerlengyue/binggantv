//go:build windows

package scan

import (
	"os/exec"
	"time"

	"binggantv/internal/winproc"
)

// scanSubprocessWaitDelay bounds draining output pipes after the process exits.
const scanSubprocessWaitDelay = 3 * time.Second

func configureScanSubprocess(cmd *exec.Cmd) {
	winproc.ConfigureMediaProcess(cmd, scanSubprocessWaitDelay)
}
