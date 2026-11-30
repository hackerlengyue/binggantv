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
