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

// isReservedWindowsDeviceName reports whether name (with or without extensions,
// e.g. "NUL.exe" or "COM1.foo.exe") names a Windows DOS device.
func isReservedWindowsDeviceName(name string) bool {
	stem := name
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	stem = strings.TrimRight(stem, " ")
	switch strings.ToUpper(stem) {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$",
		"COM0", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT0", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	}
	return false
}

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
