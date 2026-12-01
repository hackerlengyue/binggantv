package subtitle

import (
	"os/exec"

	"binggantv/internal/winproc"
)

// runSubprocess starts cmd, waits for it, and releases the OS-specific process
// tree guard once the process has exited. It is the preferred way to run a
// short-lived helper because it keeps descendants from outliving the helper on
// Windows (see startSubprocess).
func runSubprocess(cmd *exec.Cmd) error {
	release, err := startSubprocess(cmd)
	if err != nil {
		return err
	}
	waitErr := winproc.WaitInJob(cmd, release)
	// Wait only reaps the direct child. Terminate whatever it left behind in
	// its process group (a no-op on Windows, where the job object covers it).
	killSubprocessDescendants(cmd)
	return waitErr
}
