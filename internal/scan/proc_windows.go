//go:build windows

package scan

import (
	"context"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

const (
	// scanSubprocessWaitDelay bounds how long Wait keeps draining output pipes after the
	// process tree has been killed, so a stuck descendant cannot hold a scan worker.
	scanSubprocessWaitDelay = 3 * time.Second
	scanTaskkillTimeout     = 2 * time.Second
	scanTaskkillWaitDelay   = 500 * time.Millisecond
)

// configureScanSubprocess hides the FFprobe console window and tears down the whole
// process tree on cancellation, since Windows has no signalable process groups and the
// default Cancel would only terminate the direct child.
func configureScanSubprocess(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.WaitDelay = scanSubprocessWaitDelay
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	// The taskkill timeout keeps a hung taskkill from stalling cancellation or holding a
	// worker indefinitely; the direct-child fallback covers the taskkill failure path.
	// An error wrapping os.ErrProcessDone is treated by os/exec as "already exited".
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), scanTaskkillTimeout)
		defer cancel()
		kill := exec.CommandContext(ctx, "taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F")
		kill.WaitDelay = scanTaskkillWaitDelay
		kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		if err := kill.Run(); err == nil {
			return nil
		}
		return cmd.Process.Kill()
	}
}
