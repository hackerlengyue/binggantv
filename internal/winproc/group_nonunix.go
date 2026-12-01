//go:build !unix && !windows

package winproc

import "os/exec"

func RunInProcessGroup(cmd *exec.Cmd) error { return cmd.Run() }

func ProcessIsAlive(pid int) bool { return true }
