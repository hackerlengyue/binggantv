package main

import (
	"github.com/ebitengine/purego/objc"
	"github.com/egoist/mygo"
)

func init() {
	button := objc.RegisterName("standardWindowButton:")
	alpha := objc.RegisterName("setAlphaValue:")
	hidden := objc.RegisterName("setHidden:")
	applyRelayWindowChrome = func(win *mygo.Window, opacity float32) bool {
		window := objc.ID(win.NativeHandle())
		if window == 0 {
			return false
		}
		// NSWindowCloseButton, NSWindowMiniaturizeButton, NSWindowZoomButton.
		for kind := uintptr(0); kind < 3; kind++ {
			control := window.Send(button, kind)
			control.Send(alpha, float64(opacity))
			control.Send(hidden, opacity <= playerControlsFadeSkipThreshold)
		}
		return true
	}
}
