//go:build linux

package main

import (
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/egoist/mygo"
)

// On Linux MyGo draws a window's native UI itself, in a widget of its own
// type (MyGoWidget), inside a GtkGraphicsOffload. Once the window has
// WebKitGTK web views, the widget moves into a GtkOverlay over a GtkFixed
// that holds a clip widget (a MyGoWidget too) per page. A focused web view
// keeps the keyboard while the host UI shows a focused-looking field, so the
// focus transfer hands GTK's focus back to that surface widget. MyGo loads
// GTK with purego, and so does this file: the build uses CGO_ENABLED=0 on
// every platform.
//
// GTK 4 removed GtkContainer and gtk_container_get_children, so the walk
// descends with gtk_widget_get_first_child and gtk_widget_get_next_sibling.
// It never runs GTK 4 calls on a window of another toolkit (a GTK 3 MyGo
// build, whose GtkWindow* they would corrupt): the GTK 4 entry points are
// only bound once MyGo has GTK 4 loaded into the process.

// browserGTKFocusAPI bundles the GTK 4 calls the focus transfer needs. The
// widget functions are fields so tests can drive the tree walk with a fake
// widget hierarchy.
type browserGTKFocusAPI struct {
	widgetGrabFocus   func(widget uintptr) bool
	widgetType        func(widget uintptr) uintptr
	widgetFirstChild  func(widget uintptr) uintptr
	widgetNextSibling func(widget uintptr) uintptr
	widgetFocusable   func(widget uintptr) bool
	typeName          func(t uintptr) string
	typeIsA           func(t, isA uintptr) int32
	glAreaType        func() uintptr
	drawingAreaType   func() uintptr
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

// browserGTKFocusAPIFor loads the GTK 4 entry points once and reports nil
// when GTK cannot be resolved, so a host without GTK degrades to no focus
// transfer instead of failing the window.
func browserGTKFocusAPIFor() *browserGTKFocusAPI {
	browserGTKFocusOnce.Do(func() {
		browserGTKFocusLib = loadBrowserGTKFocus()
	})
	return browserGTKFocusLib
}

func loadBrowserGTKFocus() *browserGTKFocusAPI {
	// MyGo loads libgtk-4.so.1 with RTLD_GLOBAL before it makes a window.
	// Binding only when GTK 4 is already in the process keeps a GTK 3 MyGo
	// build from passing a GTK 3 GtkWindow* to GTK 4's tree walk, which
	// would corrupt it; there is nothing to hand focus to then.
	if sym, err := purego.Dlsym(purego.RTLD_DEFAULT, "gtk_widget_get_first_child"); err != nil || sym == 0 {
		return nil
	}
	lib, err := purego.Dlopen("libgtk-4.so.1", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil
	}
	var (
		grabFocus   func(widget uintptr) bool
		firstChild  func(widget uintptr) uintptr
		nextSibling func(widget uintptr) uintptr
		focusable   func(widget uintptr) bool
		typeName    func(t uintptr) string
		typeIsA     func(t, isA uintptr) int32
		glAreaType  func() uintptr
		drawingType func() uintptr
	)
	if !browserBindGTK(lib, &grabFocus, "gtk_widget_grab_focus") ||
		!browserBindGTK(lib, &firstChild, "gtk_widget_get_first_child") ||
		!browserBindGTK(lib, &nextSibling, "gtk_widget_get_next_sibling") ||
		!browserBindGTK(lib, &focusable, "gtk_widget_get_focusable") ||
		!browserBindGTK(lib, &typeName, "g_type_name") ||
		!browserBindGTK(lib, &typeIsA, "g_type_is_a") ||
		!browserBindGTK(lib, &glAreaType, "gtk_gl_area_get_type") ||
		!browserBindGTK(lib, &drawingType, "gtk_drawing_area_get_type") {
		return nil
	}
	return &browserGTKFocusAPI{
		widgetGrabFocus:   grabFocus,
		widgetType:        browserGTKWidgetType,
		widgetFirstChild:  firstChild,
		widgetNextSibling: nextSibling,
		widgetFocusable:   focusable,
		typeName:          typeName,
		typeIsA:           typeIsA,
		glAreaType:        glAreaType,
		drawingAreaType:   drawingType,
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
// A null widget, or a widget whose g_class has not been set, has no type:
// dereferencing either would fault on a widget the walk met half-built.
func browserGTKWidgetType(widget uintptr) uintptr {
	if widget == 0 {
		return 0
	}
	gClass := browserGTKPtr(widget, 0)
	if gClass == 0 {
		return 0
	}
	return browserGTKPtr(gClass, 0)
}

const (
	// browserGTKMaxWidgetChildren bounds the children read from one widget,
	// so a corrupt sibling list can never spin the focus transfer.
	browserGTKMaxWidgetChildren = 4096
	// browserGTKMaxWidgets bounds the walk as a whole, and
	// browserGTKMaxWidgetDepth its depth, for the same reason on a deeper
	// or denser corrupt tree.
	browserGTKMaxWidgets     = 16384
	browserGTKMaxWidgetDepth = 256
)

// widget ranks of the surface lookup: MyGo's named surface widget wins over
// any base GtkGLArea, which wins over a GtkDrawingArea.
const (
	browserGTKRankNone = iota
	browserGTKRankDrawing
	browserGTKRankGL
	browserGTKRankNamed
)

// findSurface returns MyGo's surface widget below the window. MyGo's surface
// is a focusable MyGoWidget; the clips of its web views are MyGoWidgets that
// are not focusable, and are skipped with the WebKit tree they hold. The base
// types cover a MyGo build without the named type. The walk iterates instead
// of recursing, with visited widgets, a depth bound and a child bound, so a
// corrupt or cyclic tree cannot hang it.
func (api *browserGTKFocusAPI) findSurface(window uintptr) uintptr {
	if window == 0 {
		return 0
	}
	best, bestRank := uintptr(0), browserGTKRankNone
	visited := make(map[uintptr]struct{}, 32)
	type walkNode struct {
		widget uintptr
		depth  int
	}
	stack := []walkNode{{widget: window}}
	for len(stack) > 0 {
		if bestRank == browserGTKRankNamed || len(visited) >= browserGTKMaxWidgets {
			break
		}
		node := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if node.widget == 0 {
			continue
		}
		if _, seen := visited[node.widget]; seen {
			continue
		}
		visited[node.widget] = struct{}{}

		widgetType := api.widgetType(node.widget)
		name := ""
		if widgetType != 0 {
			name = api.typeName(widgetType)
		}
		switch {
		case strings.HasPrefix(name, "WebKitWebView"):
			continue // the page's own widget tree is not the surface
		case name == "MyGoWidget":
			if !api.widgetFocusable(node.widget) {
				continue // a web view's clip, together with the page in it
			}
			best, bestRank = node.widget, browserGTKRankNamed
			continue
		case widgetType != 0 && api.typeIsA(widgetType, api.glAreaType()) != 0:
			if browserGTKRankGL > bestRank {
				best, bestRank = node.widget, browserGTKRankGL
			}
		case widgetType != 0 && api.typeIsA(widgetType, api.drawingAreaType()) != 0:
			if browserGTKRankDrawing > bestRank {
				best, bestRank = node.widget, browserGTKRankDrawing
			}
		}
		if node.depth >= browserGTKMaxWidgetDepth {
			continue
		}
		children := make([]uintptr, 0, 8)
		for child := api.widgetFirstChild(node.widget); child != 0 && len(children) < browserGTKMaxWidgetChildren; child = api.widgetNextSibling(child) {
			children = append(children, child)
		}
		// Reversed, so the first child is walked first, as GTK and readers
		// of a fake tree expect.
		for i := len(children) - 1; i >= 0; i-- {
			stack = append(stack, walkNode{widget: children[i], depth: node.depth + 1})
		}
	}
	return best
}
