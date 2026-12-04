package winproc

import (
	"os/exec"

	"golang.org/x/sys/windows"
)

// RunInProcessGroup gives Windows media helpers the equivalent job lifetime.
func RunInProcessGroup(cmd *exec.Cmd) error { return RunInKillOnCloseJob(cmd) }

// DetachProcessGroupCleanup is a no-op on Windows, where Kill-on-Close Job
// Objects manage subprocess lifetimes directly.
func DetachProcessGroupCleanup(*exec.Cmd) func() { return nil }

// ProcessIsAlive reports whether pid may still be running.
func ProcessIsAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	process, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return err != windows.ERROR_INVALID_PARAMETER
	}
	defer windows.CloseHandle(process)
	status, err := windows.WaitForSingleObject(process, 0)
	return err != nil || status != windows.WAIT_OBJECT_0
}
