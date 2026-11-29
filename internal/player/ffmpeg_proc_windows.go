//go:build windows

package player

import (
	"context"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

const windowsTaskkillTimeout = 2 * time.Second

func configureFFmpegProcess(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.WaitDelay <= 0 {
		cmd.WaitDelay = ffmpegWaitDelay
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	// Windows process groups cannot be signalled, so the default Cancel would
	// terminate only the direct FFmpeg child and orphan the pipeline it spawned.
	// Tear the whole process tree down with taskkill /T under a bounded timeout,
	// falling back to killing the direct child when taskkill is unavailable.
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
