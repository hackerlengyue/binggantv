//go:build linux

package main

import (
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/egoist/mygo"
)

// On Linux MyGo draws the window's native UI in a GtkGLArea (or a
// GtkDrawingArea without GL) that sits in an overlay with the WebKitGTK web
// views. A focused web view keeps the keyboard while the host UI shows a
// focused-looking field, so the focus transfer hands GTK's focus back to that
// surface widget. MyGo loads GTK with purego, and so does this file: the build
// uses CGO_ENABLED=0 on every platform.

// browserGTKFocusAPI bundles the GTK 3 calls the focus transfer needs. The
// widget functions are fields so tests can drive the tree walk with a fake
// widget hierarchy.
type browserGTKFocusAPI struct {
	widgetGrabFocus func(widget uintptr)
	widgetType      func(widget uintptr) uintptr
	widgetChildren  func(widget uintptr) []uintptr
	typeName        func(t uintptr) string
	typeIsA         func(t, isA uintptr) int32
	glAreaType      func() uintptr
	drawingAreaType func() uintptr
	containerType   func() uintptr
}

var (
	browserGTKFocusOnce sync.Once
	browserGTKFocusLib  *browserGTKFocusAPI
)

// focusBrowserNativeSurface moves GTK's keyboard focus from a tab's WebKitGTK
// web view back to the MyGo surface, so the address bar and the Find field
// receive keys after Cmd+L or Cmd+F. MyGo's Window.Focus only presents the
// window; it leaves the focus wherever the page put it.
func focusBrowserNativeSurface(bw *mygo.Window) {
	if bw == nil || bw.IsDestroyed() || !mygo.App.IsReady() {
		return
	}
	window := bw.NativeHandle()
	if window == 0 {
		return
	}
	api := browserGTKFocusAPIFor()
	if api == nil {
		return
	}
	if area := api.findSurface(window); area != 0 {
		api.widgetGrabFocus(area)
	}
}

// browserGTKFocusAPIFor loads the GTK entry points once and reports nil when
// GTK cannot be resolved, so a host without GTK degrades to no focus transfer
// instead of failing the window.
func browserGTKFocusAPIFor() *browserGTKFocusAPI {
	browserGTKFocusOnce.Do(func() {
		browserGTKFocusLib = loadBrowserGTKFocus()
	})
	return browserGTKFocusLib
}

func loadBrowserGTKFocus() *browserGTKFocusAPI {
	lib, err := purego.Dlopen("libgtk-3.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil
	}
	var (
		grabFocus     func(widget uintptr)
		containerKids func(container uintptr) uintptr
		listFree      func(list uintptr)
		typeName      func(t uintptr) string
		typeIsA       func(t, isA uintptr) int32
		glAreaType    func() uintptr
		drawingType   func() uintptr
		containerType func() uintptr
	)
	if !browserBindGTK(lib, &grabFocus, "gtk_widget_grab_focus") ||
		!browserBindGTK(lib, &containerKids, "gtk_container_get_children") ||
		!browserBindGTK(lib, &listFree, "g_list_free") ||
		!browserBindGTK(lib, &typeName, "g_type_name") ||
		!browserBindGTK(lib, &typeIsA, "g_type_is_a") ||
		!browserBindGTK(lib, &glAreaType, "gtk_gl_area_get_type") ||
		!browserBindGTK(lib, &drawingType, "gtk_drawing_area_get_type") ||
		!browserBindGTK(lib, &containerType, "gtk_container_get_type") {
		return nil
	}
	return &browserGTKFocusAPI{
		widgetGrabFocus: grabFocus,
		widgetType:      browserGTKWidgetType,
		widgetChildren: func(widget uintptr) []uintptr {
			return browserGTKWidgetChildren(containerKids, listFree, widget)
		},
		typeName:        typeName,
		typeIsA:         typeIsA,
		glAreaType:      glAreaType,
		drawingAreaType: drawingType,
		containerType:   containerType,
	}
}

// browserBindGTK registers one GTK function, reporting whether the library
// has it.
func browserBindGTK(lib uintptr, fn any, name string) bool {
	sym, err := purego.Dlsym(lib, name)
	if err != nil || sym == 0 {
		return false
	}
	purego.RegisterFunc(fn, sym)
	return true
}

// browserGTKPtr reads the pointer stored at offset in the C structure at p.
// The double conversion keeps go vet's unsafeptr check quiet for a pointer
// received from C as a uintptr, as MyGo's own GTK bindings do.
func browserGTKPtr(p, offset uintptr) uintptr {
	return *(*uintptr)(unsafe.Add(*(*unsafe.Pointer)(unsafe.Pointer(&p)), offset))
}

// browserGTKWidgetType returns the GType of a GObject: GTypeInstance's
// g_class is its first field and GTypeClass's g_type is the class's first.
func browserGTKWidgetType(widget uintptr) uintptr {
	return browserGTKPtr(browserGTKPtr(widget, 0), 0)
}

// browserGTKWidgetChildren reads the children of a GtkContainer through its
// GList, whose nodes hold data then next. The count is capped so a corrupt
// list can never spin the focus transfer.
func browserGTKWidgetChildren(containerKids func(uintptr) uintptr, listFree func(uintptr), widget uintptr) []uintptr {
	list := containerKids(widget)
	if list == 0 {
		return nil
	}
	defer listFree(list)
	out := make([]uintptr, 0, 8)
	// GList's second field is the next pointer; its width follows the
	// architecture instead of assuming 64-bit.
	nextOffset := unsafe.Sizeof(uintptr(0))
	for node := list; node != 0 && len(out) < browserGTKMaxWidgetChildren; node = browserGTKPtr(node, nextOffset) {
		out = append(out, browserGTKPtr(node, 0))
	}
	return out
}

const browserGTKMaxWidgetChildren = 4096

// widget ranks of the surface lookup: a named MyGo surface wins over any base
// GtkGLArea, which wins over a GtkDrawingArea.
const (
	browserGTKRankNone = iota
	browserGTKRankDrawing
	browserGTKRankGL
	browserGTKRankNamed
)

// findSurface returns MyGo's surface widget below the window. MyGo's
// accessibility support registers subclasses (MyGoSurfaceGLArea,
// MyGoSurfaceArea), which are matched by name; the base types cover builds
// without it. WebKit's own widget tree is skipped: its internal drawing
// widgets are not the surface.
func (api *browserGTKFocusAPI) findSurface(window uintptr) uintptr {
	best, bestRank := uintptr(0), browserGTKRankNone
	var walk func(widget uintptr)
	walk = func(widget uintptr) {
		if widget == 0 || bestRank == browserGTKRankNamed {
			return
		}
		widgetType := api.widgetType(widget)
		name := ""
		if widgetType != 0 {
			name = api.typeName(widgetType)
		}
		if strings.HasPrefix(name, "WebKitWebView") {
			return
		}
		rank := browserGTKRankNone
		switch name {
		case "MyGoSurfaceGLArea", "MyGoSurfaceArea":
			rank = browserGTKRankNamed
		default:
			switch {
			case widgetType != 0 && api.typeIsA(widgetType, api.glAreaType()) != 0:
				rank = browserGTKRankGL
			case widgetType != 0 && api.typeIsA(widgetType, api.drawingAreaType()) != 0:
				rank = browserGTKRankDrawing
			}
		}
		if rank > bestRank {
			best, bestRank = widget, rank
		}
		if bestRank == browserGTKRankNamed {
			return
		}
		if widgetType == 0 || api.typeIsA(widgetType, api.containerType()) == 0 {
			return
		}
		for _, child := range api.widgetChildren(widget) {
			walk(child)
		}
	}
	walk(window)
	return best
}
