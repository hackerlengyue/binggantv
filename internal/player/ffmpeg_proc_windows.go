//go:build windows

package player

import (
	"os/exec"

	"binggantv/internal/winproc"
)

func configureFFmpegProcess(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.WaitDelay <= 0 {
		cmd.WaitDelay = ffmpegWaitDelay
	}
	winproc.ConfigureMediaProcess(cmd, cmd.WaitDelay)
}

// startFFmpegHLSProcess starts the long-lived transmuxer in a kill-on-close
// job, which owns every descendant across the root's exit.
func startFFmpegHLSProcess(cmd *exec.Cmd) (func(), error) {
	return winproc.StartInKillOnCloseJob(cmd)
}

// waitFFmpegHLSProcess releases the job as soon as the root exits (terminating
// surviving descendants) and then waits for the direct helper.
func waitFFmpegHLSProcess(cmd *exec.Cmd, release func()) error {
	return winproc.WaitInJob(cmd, release)
}
