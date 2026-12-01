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
// to Go error handling instead of stalling desktop or headless runs. Following
// Microsoft's SetErrorMode guidance, existing process flags are preserved.
func applyWindowsErrorMode() {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	prev, _, _ := kernel32.NewProc("GetErrorMode").Call()
	if combined := prev | uintptr(windowsDefaultErrorMode); combined != prev {
		_, _, _ = kernel32.NewProc("SetErrorMode").Call(combined)
	}
}
