package main

import (
	"github.com/ebitengine/purego/objc"
	"github.com/egoist/mygo"
)

func init() {
	observeDesktopAppHidden = subscribeMacAppVisibility
	desktopWindowOccluded = macWindowOccluded
	observeDesktopWindowOcclusion = subscribeMacWindowOcclusion
}

// NSWindowOcclusionStateVisible is the AppKit bit cleared while a window is
// fully covered by another window, off screen or on another Space. The window
// still reports isVisible == true in all three cases.
const macWindowOcclusionStateVisible = 1 << 1

// macWindowOccluded reports whether AppKit considers win hidden as far as the
// display is concerned, even though MyGo still sees it as visible.
//
// All callers reach here from syncDesktopDisplayAwake, which runs on the UI
// (main) thread, and RunOnMain keeps the AppKit property read on that thread
// even if a future caller does not.
func macWindowOccluded(win *mygo.Window) bool {
	if win == nil || win.IsDestroyed() {
		return false
	}
	occluded := false
	mygo.RunOnMain(func() {
		if win.IsDestroyed() {
			return
		}
		handle := win.NativeHandle()
		if handle == 0 {
			return
		}
		state := objc.Send[uintptr](objc.ID(handle), objc.RegisterName("occlusionState"))
		occluded = state&macWindowOcclusionStateVisible == 0
	})
	return occluded
}

// subscribeMacWindowOcclusion observes AppKit's occlusion changes for every
// window of the app. AppKit posts them on the main thread whenever a window
// becomes fully covered, is uncovered, or moves between Spaces, letting the Go
// display-sleep owner re-evaluate the wake level immediately instead of on the
// next one-second hidden-state check.
func subscribeMacWindowOcclusion(changed func()) func() {
	center := objc.Send[objc.ID](objc.ID(objc.GetClass("NSNotificationCenter")), objc.RegisterName("defaultCenter"))
	notification := objc.Send[objc.ID](objc.ID(objc.GetClass("NSString")), objc.RegisterName("stringWithUTF8String:"), "NSWindowDidChangeOcclusionStateNotification")
	block := objc.NewBlock(func(_ objc.Block, _ objc.ID) { changed() })
	defer block.Release()
	observer := objc.Send[objc.ID](center, objc.RegisterName("addObserverForName:object:queue:usingBlock:"), notification, objc.ID(0), objc.ID(0), block)
	return func() {
		objc.Send[objc.ID](center, objc.RegisterName("removeObserver:"), observer)
	}
}

// AppKit posts these on the main thread. MyGo's window show/hide listeners
// cover explicit window operations, while these cover Command-H and Dock Hide.
func subscribeMacAppVisibility(changed func(bool)) func() {
	center := objc.Send[objc.ID](objc.ID(objc.GetClass("NSNotificationCenter")), objc.RegisterName("defaultCenter"))
	app := objc.Send[objc.ID](objc.ID(objc.GetClass("NSApplication")), objc.RegisterName("sharedApplication"))
	add := objc.RegisterName("addObserverForName:object:queue:usingBlock:")
	block := objc.NewBlock(func(_ objc.Block, _ objc.ID) { changed(mygo.App.IsHidden()) })
	defer block.Release()
	observers := make([]objc.ID, 0, 2)
	for _, name := range []string{"NSApplicationDidHideNotification", "NSApplicationDidUnhideNotification"} {
		notification := objc.Send[objc.ID](objc.ID(objc.GetClass("NSString")), objc.RegisterName("stringWithUTF8String:"), name)
		observers = append(observers, objc.Send[objc.ID](center, add, notification, app, objc.ID(0), block))
	}
	changed(mygo.App.IsHidden())
	return func() {
		for _, observer := range observers {
			objc.Send[objc.ID](center, objc.RegisterName("removeObserver:"), observer)
		}
	}
}
