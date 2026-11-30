package epg

import (
	"fmt"
	"runtime"
	"syscall"

	"golang.org/x/sys/windows"
)

var calendarShellExecute = windows.ShellExecute

func openWindowsCalendarFile(path string) error {
	file, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	switch err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED|windows.COINIT_DISABLE_OLE1DDE); err {
	case nil, syscall.Errno(windows.S_FALSE):
		defer windows.CoUninitialize()
	case syscall.Errno(windows.RPC_E_CHANGED_MODE):
		// The thread already has COM initialized.
	default:
		return fmt.Errorf("initialize COM: %w", err)
	}
	return calendarShellExecute(0, nil, file, nil, nil, windows.SW_SHOWNORMAL)
}
