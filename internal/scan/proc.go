package scan

import (
	"os/exec"
	"time"

	"binggantv/internal/winproc"
)

// scanSubprocessWaitDelay bounds how long Wait keeps draining output pipes after the
// process exits, so a stuck grandchild cannot hold a scan worker.
const scanSubprocessWaitDelay = 3 * time.Second

func configureScanSubprocess(cmd *exec.Cmd) {
	winproc.ConfigureMediaProcess(cmd, scanSubprocessWaitDelay)
}
