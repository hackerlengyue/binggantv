//go:build !windows

package winproc

import (
	"errors"
	"os/exec"
)

// StartInKillOnCloseJob starts cmd with the caller's process settings on Unix.
func StartInKillOnCloseJob(cmd *exec.Cmd) (func(), error) {
	if cmd == nil {
		return nil, errors.New("nil subprocess")
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func() {}, nil
}

// WaitInJob waits for the command and releases its process guard.
func WaitInJob(cmd *exec.Cmd, release func()) error {
	if release == nil {
		release = func() {}
	}
	defer release()
	if cmd == nil {
		return errors.New("nil subprocess")
	}
	return cmd.Wait()
}
