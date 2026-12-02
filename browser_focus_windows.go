//go:build windows

package main

import (
	"github.com/egoist/mygo"
	"golang.org/x/sys/windows"
)

var browserSetFocus = windows.NewLazySystemDLL("user32.dll").NewProc("SetFocus")

// MyGo forwards WM_SETFOCUS on the top-level window to its native UI surface.
// Its WebView2 child can own keyboard focus while the window is foreground.
func focusBrowserNativeSurface(bw *mygo.Window) {
	if bw == nil || bw.IsDestroyed() || !mygo.App.IsReady() {
		return
	}
	if hwnd := bw.NativeHandle(); hwnd != 0 {
		browserSetFocus.Call(hwnd)
	}
}
