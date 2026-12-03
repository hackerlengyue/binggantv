//go:build linux

package main

import "testing"

// The GTK focus transfer must stay a no-op (and never panic) when no window,
// no running app or no GTK library is available, which is what headless tests
// and systems without GTK see.
func TestWave5Lane12LinuxFocusHelperIsNilSafe(t *testing.T) {
	focusBrowserNativeSurface(nil)
	if api := loadBrowserGTKFocus(); api != nil && api.widgetGrabFocus == nil {
		t.Fatal("the GTK focus API loaded without a grab-focus entry point")
	}
	if api := browserGTKFocusAPIFor(); api != nil && api.findSurface(0) != 0 {
		t.Fatal("the surface lookup found a widget below a null window")
	}
}

// The surface lookup must prefer MyGo's own surface widget, fall back to the
// base GtkGLArea and then GtkDrawingArea, and never mistake a WebKitGTK
// internal widget for the surface the native UI is drawn in.
func TestWave5Lane12LinuxFocusSurfaceLookup(t *testing.T) {
	const (
		contType    = uintptr(1)
		webkitType  = uintptr(2)
		drawType    = uintptr(3)
		glType      = uintptr(4)
		boxType     = uintptr(5)
		namedType   = uintptr(6)
		window      = uintptr(100)
		box         = uintptr(101)
		webkitView  = uintptr(102)
		webkitChild = uintptr(103)
		drawingArea = uintptr(104)
		glArea      = uintptr(105)
		namedArea   = uintptr(106)
	)
	types := map[uintptr]uintptr{
		window: contType, box: boxType, webkitView: webkitType, webkitChild: drawType,
		drawingArea: drawType, glArea: glType, namedArea: namedType,
	}
	names := map[uintptr]string{
		contType: "GtkContainer", boxType: "GtkBox", webkitType: "WebKitWebView",
		drawType: "GtkDrawingArea", glType: "GtkGLArea", namedType: "MyGoSurfaceArea",
	}
	parents := map[uintptr]uintptr{boxType: contType, webkitType: contType}
	children := map[uintptr][]uintptr{
		window:     {box},
		box:        {webkitView, drawingArea, glArea},
		webkitView: {webkitChild},
	}
	api := &browserGTKFocusAPI{
		widgetGrabFocus: func(uintptr) {},
		widgetType:      func(w uintptr) uintptr { return types[w] },
		widgetChildren:  func(w uintptr) []uintptr { return children[w] },
		typeName:        func(typ uintptr) string { return names[typ] },
		typeIsA: func(typ, want uintptr) int32 {
			if typ == want || parents[typ] == want {
				return 1
			}
			return 0
		},
		glAreaType:      func() uintptr { return glType },
		drawingAreaType: func() uintptr { return drawType },
		containerType:   func() uintptr { return contType },
	}

	// The base GtkGLArea wins over the drawing area, and WebKit's internal
	// drawing widget is skipped entirely.
	if got := api.findSurface(window); got != glArea {
		t.Fatalf("surface lookup = %d, want the GtkGLArea %d", got, glArea)
	}
	// Without the GL area the plain drawing area is the surface.
	types[glArea] = boxType
	if got := api.findSurface(window); got != drawingArea {
		t.Fatalf("surface lookup without GL = %d, want the drawing area %d", got, drawingArea)
	}
	// MyGo's named accessibility subclass outranks both base types.
	children[box] = []uintptr{webkitView, drawingArea, namedArea}
	if got := api.findSurface(window); got != namedArea {
		t.Fatalf("surface lookup = %d, want the named surface %d", got, namedArea)
	}
	// A tree with no surface at all reports none.
	children[box] = []uintptr{webkitView}
	delete(types, drawingArea)
	if got := api.findSurface(window); got != 0 {
		t.Fatalf("surface lookup without a surface = %d, want 0", got)
	}
}
