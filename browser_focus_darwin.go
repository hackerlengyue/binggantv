//go:build darwin

package main

import (
	"github.com/ebitengine/purego/objc"
	"github.com/egoist/mygo"
)

var (
	selBrowserContentView    = objc.RegisterName("contentView")
	selBrowserSubviews       = objc.RegisterName("subviews")
	selBrowserSubviewCount   = objc.RegisterName("count")
	selBrowserSubviewAtIndex = objc.RegisterName("objectAtIndex:")
	selBrowserFirstResponder = objc.RegisterName("makeFirstResponder:")
)

// focusBrowserNativeSurface moves AppKit's first responder out of a tab's WKWebView and back to
// the window's MyGo surface, so the address bar and the Find field actually receive keys after
// Cmd+L or Cmd+F. MyGo's Window.Focus only makes the window key and activates the app; it leaves
// the responder wherever the page put it, and a WKWebView keeps the keyboard while its host UI
// shows a focused-looking field.
func focusBrowserNativeSurface(bw *mygo.Window) {
	if bw == nil || bw.IsDestroyed() || !mygo.App.IsReady() {
		return
	}
	window := objc.ID(bw.NativeHandle())
	if window == 0 {
		return
	}
	surface := browserSurfaceUnder(window)
	if surface == 0 {
		return
	}
	window.Send(selBrowserFirstResponder, surface)
}

// browserSurfaceUnder finds the MyGoSurfaceView below window's content view. MyGo registers the
// class lazily, when the window's first surface is created, so the lookup stays per call instead
// of being cached at package init.
func browserSurfaceUnder(window objc.ID) objc.ID {
	class := objc.GetClass("MyGoSurfaceView")
	if class == 0 {
		return 0
	}
	root := window.Send(selBrowserContentView)
	return browserViewOfClass(root, class)
}

// browserViewOfClass walks a view tree for the first instance of class. MyGo adds the surface to
// the window's content view and layers web view clip views next to it, so the walk is shallow.
func browserViewOfClass(view objc.ID, class objc.Class) objc.ID {
	if view == 0 {
		return 0
	}
	if view.Class() == class {
		return view
	}
	subviews := view.Send(selBrowserSubviews)
	if subviews == 0 {
		return 0
	}
	count := objc.Send[uint](subviews, selBrowserSubviewCount)
	for i := uint(0); i < count; i++ {
		if found := browserViewOfClass(subviews.Send(selBrowserSubviewAtIndex, i), class); found != 0 {
			return found
		}
	}
	return 0
}
