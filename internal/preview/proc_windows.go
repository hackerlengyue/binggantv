//go:build windows

package preview

import (
	"context"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

const windowsTaskkillTimeout = 2 * time.Second

func configureSubprocess(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.WaitDelay = subprocessWaitDelay
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	// Windows has no signalable process groups, so the default Cancel would
	// only terminate the direct FFmpeg child and could leak descendants it
	// spawned. Tear the whole process tree down with taskkill /T under a
	// bounded timeout so a hung taskkill cannot stall cancellation or hold a
	// capture slot indefinitely, falling back to terminating the direct child
	// (an error wrapping os.ErrProcessDone is treated by os/exec as "already
	// exited", so a racing exit stays clean).
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), windowsTaskkillTimeout)
		defer cancel()
		kill := exec.CommandContext(ctx, "taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F")
		kill.WaitDelay = 500 * time.Millisecond
		kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		if err := kill.Run(); err == nil {
			return nil
		}
		return cmd.Process.Kill()
	}
}
