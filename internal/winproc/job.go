package winproc

import "os/exec"

// RunInKillOnCloseJob waits for cmd and releases its process tree afterwards.
func RunInKillOnCloseJob(cmd *exec.Cmd) error {
	release, err := StartInKillOnCloseJob(cmd)
	if err != nil {
		return err
	}
	defer release()
	return cmd.Wait()
}
