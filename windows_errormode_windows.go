//go:build windows

package main

import "syscall"

const (
	semFailCriticalErrors   = 0x0001
	semNoGPFaultErrorBox    = 0x0002
	semNoOpenFileErrorBox   = 0x8000
	windowsDefaultErrorMode = semFailCriticalErrors | semNoGPFaultErrorBox | semNoOpenFileErrorBox
)

func init() {
	applyWindowsErrorMode()
}

// applyWindowsErrorMode suppresses blocking Windows modal dialogs for missing
// DLLs, media/file-open errors, and helper faults so failures return directly
// to Go error handling instead of stalling desktop or headless runs.
func applyWindowsErrorMode() {
	proc := syscall.NewLazyDLL("kernel32.dll").NewProc("SetErrorMode")
	if err := proc.Find(); err != nil {
		return
	}
	_, _, _ = proc.Call(uintptr(windowsDefaultErrorMode))
}
