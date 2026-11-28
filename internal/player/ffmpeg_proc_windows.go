package player

import (
	"os/exec"
	"syscall"
)

func configureFFmpegProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}
