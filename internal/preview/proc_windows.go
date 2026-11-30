//go:build windows

package preview

import (
	"os/exec"

	"binggantv/internal/winproc"
)

func configureSubprocess(cmd *exec.Cmd) {
	winproc.ConfigureMediaProcess(cmd, subprocessWaitDelay)
}
