//go:build !unix && !windows

package winproc

import (
	"errors"
	"os/exec"
	"time"
)

// ConfigureMediaProcess sets a bounded pipe wait delay on non-Unix, non-Windows targets.
func ConfigureMediaProcess(cmd *exec.Cmd, waitDelay time.Duration) {
	if cmd != nil {
		cmd.WaitDelay = waitDelay
	}
}

func RunInProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil {
		return errors.New("nil subprocess")
	}
	return cmd.Run()
}

func ProcessIsAlive(pid int) bool { return true }

// DetachProcessGroupCleanup is a no-op outside Unix.
func DetachProcessGroupCleanup(*exec.Cmd) func() { return nil }
