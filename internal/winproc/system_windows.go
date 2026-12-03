package winproc

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// SystemToolPath resolves a system executable by its filename. An empty
// result means the system directory could not be resolved or the name is invalid.
func SystemToolPath(name string) string {
	if !filepath.IsLocal(name) || strings.ContainsAny(name, `/\:<>"|?*`) || strings.IndexByte(name, 0) >= 0 ||
		strings.HasSuffix(name, " ") || strings.HasSuffix(name, ".") ||
		isReservedWindowsDeviceName(name) || !strings.EqualFold(filepath.Ext(name), ".exe") {
		return ""
	}
	dir, err := windows.GetSystemDirectory()
	if err != nil || !filepath.IsAbs(dir) {
		return ""
	}
	return filepath.Join(dir, name)
}

// ConfigureMediaProcess suppresses the helper console and bounds tree teardown.
func ConfigureMediaProcess(cmd *exec.Cmd, waitDelay time.Duration) {
	if cmd == nil {
		return
	}
	cmd.WaitDelay = waitDelay
	var attrs syscall.SysProcAttr
	if cmd.SysProcAttr != nil {
		attrs = *cmd.SysProcAttr
	}
	attrs.HideWindow = true
	attrs.CreationFlags |= windows.CREATE_NO_WINDOW
	cmd.SysProcAttr = &attrs
	// os/exec rejects a Cancel callback on commands created without a context.
	if cmd.Cancel != nil {
		cmd.Cancel = func() error { return killProcessTree(cmd.Process) }
	}
}

func killProcessTree(process *os.Process) error {
	if process == nil || process.Pid <= 0 {
		return nil
	}
	// Hold the process handle while using its PID so Windows cannot recycle it.
	var killErr error
	if err := process.WithHandle(func(handle uintptr) {
		if status, err := windows.WaitForSingleObject(windows.Handle(handle), 0); err == nil && status == windows.WAIT_OBJECT_0 {
			killErr = os.ErrProcessDone
			return
		}
		if path := SystemToolPath("taskkill.exe"); path != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			kill := exec.CommandContext(ctx, path, "/PID", strconv.Itoa(process.Pid), "/T", "/F")
			kill.WaitDelay = 500 * time.Millisecond
			kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
			if err := kill.Run(); err == nil {
				return
			}
		}
		killErr = process.Kill()
	}); err != nil {
		return process.Kill()
	}
	return killErr
}
