//go:build !windows

package winproc

import "os/exec"

// StartInKillOnCloseJob starts cmd with the caller's process settings on Unix.
func StartInKillOnCloseJob(cmd *exec.Cmd) (func(), error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func() {}, nil
}

// WaitInJob waits for the command and releases its process guard.
func WaitInJob(cmd *exec.Cmd, release func()) error {
	defer release()
	return cmd.Wait()
}
