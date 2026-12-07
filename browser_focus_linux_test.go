//go:build linux

package main

import (
	"testing"
	"time"
)

// fakeBrowserGTKTree drives findSurface without a live GTK: widget handles
// map to a GType, to the types they derive from, to their first child and
// next sibling (GTK 4's traversal), and to whether they take focus.
type fakeBrowserGTKTree struct {
	types     map[uintptr]uintptr
	names     map[uintptr]string
	supers    map[uintptr][]uintptr
	first     map[uintptr]uintptr
	next      map[uintptr]uintptr
	focusable map[uintptr]bool
	glType    uintptr
	drawType  uintptr
}

func newFakeBrowserGTKTree() *fakeBrowserGTKTree {
	return &fakeBrowserGTKTree{
		types:     map[uintptr]uintptr{},
		names:     map[uintptr]string{},
		supers:    map[uintptr][]uintptr{},
		first:     map[uintptr]uintptr{},
		next:      map[uintptr]uintptr{},
		focusable: map[uintptr]bool{},
	}
}

func (f *fakeBrowserGTKTree) api() *browserGTKFocusAPI {
	return &browserGTKFocusAPI{
		widgetGrabFocus:   func(w uintptr) bool { return w != 0 },
		widgetType:        func(w uintptr) uintptr { return f.types[w] },
		widgetFirstChild:  func(w uintptr) uintptr { return f.first[w] },
		widgetNextSibling: func(w uintptr) uintptr { return f.next[w] },
		widgetFocusable:   func(w uintptr) bool { return f.focusable[w] },
		typeName:          func(t uintptr) string { return f.names[t] },
		typeIsA: func(t, want uintptr) int32 {
			if t == want {
				return 1
			}
			for _, super := range f.supers[t] {
				if super == want {
					return 1
				}
			}
			return 0
		},
		glAreaType:      func() uintptr { return f.glType },
		drawingAreaType: func() uintptr { return f.drawType },
	}
}

// lookupBrowserSurface runs the surface lookup with a deadline, so a tree
// walk that fails to honor its cycle or depth bounds fails the test instead
// of hanging it.
func lookupBrowserSurface(t *testing.T, api *browserGTKFocusAPI, window uintptr) uintptr {
	t.Helper()
	done := make(chan uintptr, 1)
	go func() { done <- api.findSurface(window) }()
	select {
	case got := <-done:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("the surface lookup did not terminate on the faked widget tree")
		return 0
	}
}

// The GTK focus transfer must stay a no-op (and never panic) when no window,
// no running app or no GTK library is available, which is what headless tests
// and systems without GTK see.
func TestBrowserFocusLinuxNilSafe(t *testing.T) {
	focusBrowserNativeSurface(nil)
	if api := loadBrowserGTKFocus(); api != nil {
		if api.widgetGrabFocus == nil {
			t.Fatal("the GTK focus API loaded without a grab-focus entry point")
		}
		if got := lookupBrowserSurface(t, api, 0); got != 0 {
			t.Fatalf("the surface lookup found %d below a null window", got)
		}
	}
	tree := newFakeBrowserGTKTree()
	if got := lookupBrowserSurface(t, tree.api(), 0); got != 0 {
		t.Fatalf("the fake surface lookup found %d below a null window", got)
	}
}

// The surface lookup must find MyGo's focusable MyGoWidget surface — not the
// non-focusable MyGoWidget clips of web views, nor anything in the WebKit
// tree — and fall back to the base GtkGLArea and then GtkDrawingArea.
func TestBrowserFocusLinuxSurfaceLookup(t *testing.T) {
	const (
		windowType  = uintptr(1)
		boxType     = uintptr(2)
		overlayType = uintptr(3)
		fixedType   = uintptr(4)
		mygoType    = uintptr(5)
		webkitType  = uintptr(6)
		drawingType = uintptr(7)
		glType      = uintptr(8)

		window    = uintptr(100)
		box       = uintptr(101)
		overlay   = uintptr(102)
		fixed     = uintptr(103)
		clip      = uintptr(104)
		page      = uintptr(105)
		pageChild = uintptr(106)
		area      = uintptr(107)
		drawArea  = uintptr(108)
		glArea    = uintptr(109)
	)
	tree := newFakeBrowserGTKTree()
	tree.names = map[uintptr]string{
		windowType: "GtkWindow", boxType: "GtkBox", overlayType: "GtkOverlay",
		fixedType: "GtkFixed", mygoType: "MyGoWidget", webkitType: "WebKitWebView",
		drawingType: "GtkDrawingArea", glType: "GtkGLArea",
	}
	tree.types = map[uintptr]uintptr{
		window: windowType, box: boxType, overlay: overlayType, fixed: fixedType,
		clip: mygoType, page: webkitType, pageChild: drawingType, area: mygoType,
	}
	tree.first[window] = box
	tree.first[box] = overlay
	tree.first[overlay] = fixed
	tree.first[fixed] = clip
	tree.next[fixed] = area
	tree.first[clip] = page
	tree.first[page] = pageChild
	// MyGo makes the surface focusable; a web view's clip it leaves not.
	tree.focusable[area] = true
	tree.glType, tree.drawType = glType, drawingType
	api := tree.api()

	// The focusable MyGoWidget wins even though the web view clip, a
	// MyGoWidget too, comes first in the overlay.
	if got := lookupBrowserSurface(t, api, window); got != area {
		t.Fatalf("surface lookup = %d, want the MyGoWidget surface %d", got, area)
	}

	// The base GtkGLArea wins over the drawing area without MyGo's type.
	tree.focusable[area] = false
	tree.types[area] = boxType
	tree.types[drawArea] = drawingType
	tree.types[glArea] = glType
	tree.next[fixed] = drawArea
	tree.next[drawArea] = glArea
	if got := lookupBrowserSurface(t, api, window); got != glArea {
		t.Fatalf("surface lookup = %d, want the GtkGLArea %d", got, glArea)
	}

	// Without the GL area the plain drawing area is the surface.
	tree.types[glArea] = boxType
	if got := lookupBrowserSurface(t, api, window); got != drawArea {
		t.Fatalf("surface lookup without GL = %d, want the drawing area %d", got, drawArea)
	}

	// WebKit's own drawing widget is not the surface: with the drawing
	// area gone, nothing is found. The page hangs off the overlay here, so
	// its clip is not what keeps the walk out of it.
	delete(tree.first, clip)
	tree.first[overlay] = fixed
	tree.next[fixed] = page
	delete(tree.types, drawArea)
	delete(tree.types, glArea)
	if got := lookupBrowserSurface(t, api, window); got != 0 {
		t.Fatalf("surface lookup inside WebKit = %d, want 0", got)
	}
}

// A corrupt or cyclic widget tree must not hang the focus transfer: the walk
// stops at its visited, sibling, depth and widget bounds.
func TestBrowserFocusLinuxTreeBounds(t *testing.T) {
	const (
		boxType  = uintptr(1)
		mygoType = uintptr(2)

		window = uintptr(100)
		box    = uintptr(101)
		area   = uintptr(102)
	)
	tree := newFakeBrowserGTKTree()
	tree.names[boxType] = "GtkBox"
	tree.names[mygoType] = "MyGoWidget"
	tree.types[window], tree.types[box], tree.types[area] = boxType, boxType, mygoType
	tree.focusable[area] = true
	api := tree.api()

	// A sibling list that loops back on itself.
	tree.first[window] = box
	tree.first[box] = area
	tree.next[area] = area
	if got := lookupBrowserSurface(t, api, window); got != area {
		t.Fatalf("surface lookup through a looping sibling list = %d, want %d", got, area)
	}

	// A parent cycle: a box's sibling is the box that holds it, and the
	// surface is under the looping box.
	loop := uintptr(103)
	tree.types[loop] = boxType
	tree.first[window] = box
	tree.first[box] = loop
	tree.next[loop] = box
	tree.first[loop] = area
	tree.next[area] = 0
	if got := lookupBrowserSurface(t, api, window); got != area {
		t.Fatalf("surface lookup through a parent cycle = %d, want %d", got, area)
	}

	// A tree deeper than the walk follows leaves the surface unfound
	// instead of walking forever.
	deep := newFakeBrowserGTKTree()
	deep.names[boxType], deep.names[mygoType] = "GtkBox", "MyGoWidget"
	chain := make([]uintptr, browserGTKMaxWidgetDepth+2)
	for i := range chain {
		chain[i] = uintptr(1000 + i)
		deep.types[chain[i]] = boxType
	}
	deep.types[area], deep.focusable[area] = mygoType, true
	for i := 0; i+1 < len(chain); i++ {
		deep.first[chain[i]] = chain[i+1]
	}
	deep.first[chain[len(chain)-1]] = area
	if got := lookupBrowserSurface(t, deep.api(), chain[0]); got != 0 {
		t.Fatalf("surface lookup below the depth bound = %d, want 0", got)
	}
}
