package subtitle

import "os/exec"

// runSubprocess starts cmd, waits for it, and releases the OS-specific process
// tree guard as soon as the direct helper exits (before os/exec joins pipe
// copiers, so a descendant holding stdout open cannot trigger ErrWaitDelay or
// outlive the helper).
func runSubprocess(cmd *exec.Cmd) error {
	release, err := startSubprocess(cmd)
	if err != nil {
		return err
	}
	return waitSubprocess(cmd, release)
}
