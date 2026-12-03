package main

import (
	"github.com/ebitengine/purego/objc"
	"github.com/egoist/mygo"
)

func init() {
	observeDesktopAppHidden = subscribeMacAppVisibility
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
