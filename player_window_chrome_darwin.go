package main

import (
	"github.com/ebitengine/purego/objc"
	"github.com/egoist/mygo"
)

// nsWindowStyleMaskFullScreen is the style mask bit a window carries while it
// is in macOS native fullscreen (NSWindowStyleMaskFullScreen).
const nsWindowStyleMaskFullScreen = 1 << 14

var (
	darwinSelNew             objc.SEL
	darwinSelDrain           objc.SEL
	darwinSelStringWithUTF8  objc.SEL
	darwinSelAppearanceNamed objc.SEL
	darwinSelSetAppearance   objc.SEL
)

func init() {
	button := objc.RegisterName("standardWindowButton:")
	alpha := objc.RegisterName("setAlphaValue:")
	hidden := objc.RegisterName("setHidden:")
	styleMask := objc.RegisterName("styleMask")
	darwinSelNew = objc.RegisterName("new")
	darwinSelDrain = objc.RegisterName("drain")
	darwinSelStringWithUTF8 = objc.RegisterName("stringWithUTF8String:")
	darwinSelAppearanceNamed = objc.RegisterName("appearanceNamed:")
	darwinSelSetAppearance = objc.RegisterName("setAppearance:")

	applyRelayWindowChrome = func(win *mygo.Window, opacity float32) bool {
		if win == nil || win.IsDestroyed() {
			return false
		}
		var applied bool
		mygo.RunOnMain(func() {
			if win.IsDestroyed() {
				return
			}
			window := objc.ID(win.NativeHandle())
			if window == 0 {
				return
			}
			pool := objc.ID(objc.GetClass("NSAutoreleasePool")).Send(darwinSelNew)
			defer pool.Send(darwinSelDrain)
			// AppKit reparents the standard buttons into the fullscreen title bar
			// and reveals them itself when the pointer reaches the top edge. Hiding
			// or zeroing them there leaves the bar blank, with no close, minimize
			// or exit-fullscreen control.
			effOpacity := opacity
			if objc.Send[uint](window, styleMask)&nsWindowStyleMaskFullScreen != 0 {
				effOpacity = 1
			}
			// NSWindowCloseButton, NSWindowMiniaturizeButton, NSWindowZoomButton.
			for kind := uintptr(0); kind < 3; kind++ {
				control := window.Send(button, kind)
				control.Send(alpha, float64(effOpacity))
				control.Send(hidden, effOpacity <= playerControlsFadeSkipThreshold)
			}
			applied = true
		})
		return applied
	}
	windowButtonsAppearanceApplier = applyDarwinWindowButtonsAppearance
}

// applyDarwinWindowButtonsAppearance sets the NSAppearance that drives a
// window's title bar, its traffic lights and the fullscreen title bar macOS
// slides down on hover. MyGo's SetWindowButtonsTheme is a no-op on macOS, so
// without this the always-black player windows keep the system Light Aqua
// fullscreen bar over the pure-black video canvas.
//
// All Objective-C calls run on AppKit's main thread inside an autorelease pool
// so callers from any goroutine are safe and leak-free.
func applyDarwinWindowButtonsAppearance(w *mygo.Window, theme mygo.ThemeSource) bool {
	if w == nil || w.IsDestroyed() {
		return false
	}
	var applied bool
	mygo.RunOnMain(func() {
		if w.IsDestroyed() {
			return
		}
		window := objc.ID(w.NativeHandle())
		if window == 0 {
			return
		}
		pool := objc.ID(objc.GetClass("NSAutoreleasePool")).Send(darwinSelNew)
		defer pool.Send(darwinSelDrain)
		var name string
		switch theme {
		case mygo.ThemeDark:
			name = "NSAppearanceNameDarkAqua"
		case mygo.ThemeLight:
			name = "NSAppearanceNameAqua"
		}
		// ThemeSystem passes a nil appearance, which follows the system again.
		var appearance objc.ID
		if name != "" {
			nsName := objc.Send[objc.ID](objc.ID(objc.GetClass("NSString")), darwinSelStringWithUTF8, name)
			appearance = objc.Send[objc.ID](objc.ID(objc.GetClass("NSAppearance")), darwinSelAppearanceNamed, nsName)
		}
		window.Send(darwinSelSetAppearance, appearance)
		applied = true
	})
	return applied
}
