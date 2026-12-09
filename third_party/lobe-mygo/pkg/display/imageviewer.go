package display

import (
	"math"
	"slices"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

const (
	viewerMargin     = 24
	viewerMaxScale   = 8
	wheelSensitivity = 0.002
	zoomStep         = 1.5
	doubleClickHold  = 250 * time.Millisecond
	switchFromScale  = 0.96
)

var (
	openSpring  = ui.Animation{Spring: ui.SpringOptions{Stiffness: 304.6, Damping: 29.67, Mass: 1}}
	resetSpring = ui.Animation{Spring: ui.SpringOptions{Stiffness: 300, Damping: 30, Mass: 1}}
	pushSpring  = ui.Animation{Spring: ui.SpringOptions{Stiffness: 304.6, Damping: 34.9, Mass: 1}}
	viewerFade  = ui.Animation{Duration: 150 * time.Millisecond, Ease: motion.EaseOut}
	chromeFade  = ui.Animation{Duration: 200 * time.Millisecond, Ease: motion.EaseOut, Delay: 150 * time.Millisecond}
)

type viewerItem struct {
	id         int
	src        ui.ImageSource
	alt        string
	onDownload func(ui.ImageSource)
	// bounds returns where the thumbnail shows, read as the viewer opens and closes.
	bounds func() ui.Rect
}

// imageViewer is the state of one image preview: what is shown, where it flies from and its zoom
// and pan, which it follows as signals, and the animated values that carry it there.
type imageViewer struct {
	c *ui.Context

	open, shown, pendingClick *ui.Signal[bool]
	index, itemsRev           *ui.Signal[int]
	scale, x, y               *ui.Signal[float32]
	quarter                   *ui.Signal[int]
	from, viewport            *ui.Signal[ui.Rect]

	progress, fade, chromeA, arrival *ui.Animated
	width, height, offX, offY, turn  *ui.Animated

	items         []viewerItem
	nextItemID    int
	currentItemID int
	activeItem    viewerItem
	cancelClick   func()
	built         bool
	disposed      bool
}

func (v *imageViewer) addItem(item viewerItem) int {
	v.nextItemID++
	item.id = v.nextItemID
	v.items = append(v.items, item)
	if v.shown.Peek() && v.currentItemID != 0 && v.indexOf(v.currentItemID) < 0 {
		// A replacement mounted after the previous active item unmounted:
		// adopt it and retire any pending click timer belonging to the old image.
		v.currentItemID = item.id
		v.activeItem = item
		v.pendingClick.Set(false)
		v.cancelPending()
		v.scale.Set(1)
		v.x.Set(0)
		v.y.Set(0)
		v.quarter.Set(0)
		v.index.Set(len(v.items) - 1)
	}
	v.itemsRev.Set(v.itemsRev.Peek() + 1)
	return item.id
}

func (v *imageViewer) syncOrder() {
	if !v.sortByBounds() {
		return
	}
	if v.shown.Peek() && v.currentItemID != 0 {
		if idx := v.indexOf(v.currentItemID); idx >= 0 && idx != v.index.Peek() {
			v.index.Set(idx)
		}
	}
	v.itemsRev.Set(v.itemsRev.Peek() + 1)
}

func (v *imageViewer) removeItem(id int) {
	for i, it := range v.items {
		if it.id == id {
			v.items = append(v.items[:i], v.items[i+1:]...)
			break
		}
	}
	if v.shown.Peek() && v.currentItemID != 0 {
		if idx := v.indexOf(v.currentItemID); idx >= 0 {
			if idx != v.index.Peek() {
				v.index.Set(idx)
			}
		} else if len(v.items) > 0 {
			clamped := min(max(v.index.Peek(), 0), len(v.items)-1)
			v.currentItemID = v.items[clamped].id
			v.activeItem = v.items[clamped]
			v.pendingClick.Set(false)
			v.cancelPending()
			v.scale.Set(1)
			v.x.Set(0)
			v.y.Set(0)
			v.quarter.Set(0)
			v.index.Set(clamped)
		}
	}
	v.itemsRev.Set(v.itemsRev.Peek() + 1)
}

func (v *imageViewer) sortByBounds() bool {
	if len(v.items) <= 1 {
		return false
	}
	type measured struct {
		item viewerItem
		rect ui.Rect
	}
	list := make([]measured, len(v.items))
	for i, it := range v.items {
		var r ui.Rect
		if it.bounds != nil {
			r = it.bounds()
		}
		if r.W <= 0 && r.H <= 0 {
			return false
		}
		list[i] = measured{item: it, rect: r}
	}
	slices.SortStableFunc(list, func(a, b measured) int {
		// Compare vertical centers for a strict, transitive total order:
		// center-aligned rows of mixed heights share the same center Y and
		// order left-to-right by X, while staggered/grid rows never cycle.
		acy := a.rect.Y + a.rect.H/2
		bcy := b.rect.Y + b.rect.H/2
		if dy := acy - bcy; dy < -1 {
			return -1
		} else if dy > 1 {
			return 1
		}
		if dx := a.rect.X - b.rect.X; dx < -1 {
			return -1
		} else if dx > 1 {
			return 1
		}
		return a.item.id - b.item.id
	})
	changed := false
	for i, m := range list {
		if v.items[i].id != m.item.id {
			changed = true
		}
		v.items[i] = m.item
	}
	return changed
}

func (v *imageViewer) indexOf(id int) int {
	for i, it := range v.items {
		if it.id == id {
			return i
		}
	}
	return -1
}

func (v *imageViewer) itemCount() int {
	_ = v.itemsRev.Get()
	return len(v.items)
}

// newImageViewer makes the viewer's signals. Call it while a view is made.
func newImageViewer() *imageViewer {
	return &imageViewer{
		c:            ui.Current(),
		open:         ui.NewSignal(false),
		shown:        ui.NewSignal(false),
		pendingClick: ui.NewSignal(false).OwnedWrite(),
		index:        ui.NewSignal(0).OwnedWrite(),
		itemsRev:     ui.NewSignal(0).OwnedWrite(),
		scale:        ui.NewSignal(float32(1)).OwnedWrite(),
		x:            ui.NewSignal(float32(0)).OwnedWrite(),
		y:            ui.NewSignal(float32(0)).OwnedWrite(),
		quarter:      ui.NewSignal(0).OwnedWrite(),
		from:         ui.NewSignal(ui.Rect{}),
		viewport:     ui.NewSignal(ui.Rect{}),
	}
}

// values makes the animated values the viewer moves by, once its items are known.
func (v *imageViewer) values() {
	if v.built {
		return
	}
	v.built = true
	v.progress = ui.AnimateTo(v.progressValue, openSpring)
	v.fade = ui.AnimateTo(func() float32 { return b2f(v.open.Get()) }, viewerFade)
	v.chromeA = ui.AnimateTo(v.chromeValue, chromeFade)
	v.arrival = ui.NewAnimated(1, pushSpring)
	v.width = ui.AnimateTo(func() float32 { w, _ := v.sizeValues(); return w }, resetSpring)
	v.height = ui.AnimateTo(func() float32 { _, h := v.sizeValues(); return h }, resetSpring)
	v.offX = ui.AnimateTo(func() float32 { return v.x.Get() }, resetSpring)
	v.offY = ui.AnimateTo(func() float32 { return v.y.Get() }, resetSpring)
	v.turn = ui.AnimateTo(v.turnValue, resetSpring)
	ui.Watch(func() float32 { return v.progress.Get() }, func(p, _ float32) {
		if !v.open.Peek() && p <= 0.001 {
			v.shown.Set(false)
		}
	})
}

func (v *imageViewer) progressValue() float32 {
	if v.open.Get() && v.viewport.Get().W > 0 {
		return 1
	}
	return 0
}

func (v *imageViewer) chromeValue() float32 {
	return v.progressValue()
}

func (v *imageViewer) itemAt(i int) viewerItem {
	if len(v.items) == 0 {
		return v.activeItem
	}
	return v.items[min(max(i, 0), len(v.items)-1)]
}

func (v *imageViewer) itemAtTracked(i int) viewerItem {
	_ = v.itemsRev.Get()
	return v.itemAt(i)
}

func naturalSize(src ui.ImageSource, quarter int) (w, h float32) {
	w, h = ui.ImageSize(src)
	if quarter%2 != 0 {
		w, h = h, w
	}
	return w, h
}

func fitOf(item viewerItem, viewport, from ui.Rect, quarter int) ui.Rect {
	nw, nh := naturalSize(item.src, quarter)
	vw, vh := viewport.W, viewport.H
	if nw <= 0 || nh <= 0 || vw <= 0 || vh <= 0 {
		return from
	}
	scale := max(min((vw-2*viewerMargin)/nw, (vh-2*viewerMargin)/nh, 1), 0)
	w, h := nw*scale, nh*scale
	return ui.Rect{X: (vw - w) / 2, Y: (vh - h) / 2, W: w, H: h}
}

func (v *imageViewer) fitValue() ui.Rect {
	return fitOf(v.itemAtTracked(v.index.Get()), v.viewport.Get(), v.from.Get(), v.quarter.Get())
}

func (v *imageViewer) fitPeek() ui.Rect {
	return fitOf(v.itemAt(v.index.Peek()), v.viewport.Peek(), v.from.Peek(), v.quarter.Peek())
}

func (v *imageViewer) sizeValues() (w, h float32) {
	fit := v.fitValue()
	effW, effH := fit.W*v.scale.Get(), fit.H*v.scale.Get()
	if v.quarter.Get()%2 != 0 {
		effW, effH = effH, effW
	}
	return effW, effH
}

func (v *imageViewer) sizeValuesPeek() (w, h float32) {
	fit := v.fitPeek()
	effW, effH := fit.W*v.scale.Peek(), fit.H*v.scale.Peek()
	if v.quarter.Peek()%2 != 0 {
		effW, effH = effH, effW
	}
	return effW, effH
}

func (v *imageViewer) turnValue() float32 {
	q := v.quarter.Get()
	if v.open.Get() {
		return float32(q * 90)
	}
	return float32(math.Round(float64(q)/4) * 360)
}

func (v *imageViewer) turnPeek() float32 {
	q := v.quarter.Peek()
	if v.open.Peek() {
		return float32(q * 90)
	}
	return float32(math.Round(float64(q)/4) * 360)
}

// snap jumps the measured values to where the current zoom and turn put them, as a pinch, a wheel
// or a switch of images does rather than gliding there.
func (v *imageViewer) snap() {
	if !v.built {
		return
	}
	w, h := v.sizeValuesPeek()
	v.width.Jump(w)
	v.height.Jump(h)
	v.offX.Jump(v.x.Peek())
	v.offY.Jump(v.y.Peek())
	v.turn.Jump(v.turnPeek())
}

func (v *imageViewer) openItem(id int, from ui.Rect) {
	v.sortByBounds()
	if idx := v.indexOf(id); idx >= 0 {
		v.openAt(idx, from)
	}
}

func (v *imageViewer) openAt(index int, from ui.Rect) {
	if len(v.items) == 0 {
		return
	}
	idx := min(max(index, 0), len(v.items)-1)
	v.currentItemID = v.items[idx].id
	v.activeItem = v.items[idx]
	v.index.Set(idx)
	v.from.Set(from)
	v.scale.Set(1)
	v.x.Set(0)
	v.y.Set(0)
	v.quarter.Set(0)
	v.pendingClick.Set(false)
	v.cancelPending()
	v.arrival.Jump(1)
	v.shown.Set(true)
	v.open.Set(true)
	v.snap()
}

func (v *imageViewer) close() {
	v.pendingClick.Set(false)
	v.cancelPending()
	if item := v.itemAt(v.index.Peek()); item.bounds != nil {
		v.from.Set(item.bounds())
	}
	v.open.Set(false)
	if v.built {
		v.chromeA.Jump(0)
	}
}

func (v *imageViewer) cancelPending() {
	if v.cancelClick != nil {
		v.cancelClick()
		v.cancelClick = nil
	}
}

func (v *imageViewer) showIndex(i int) {
	if len(v.items) == 0 {
		return
	}
	idx := min(max(i, 0), len(v.items)-1)
	v.currentItemID = v.items[idx].id
	v.activeItem = v.items[idx]
	v.index.Set(idx)
	v.scale.Set(1)
	v.x.Set(0)
	v.y.Set(0)
	v.quarter.Set(0)
	v.pendingClick.Set(false)
	v.cancelPending()
	if v.built {
		v.arrival.Jump(0)
		v.arrival.Set(1)
	}
	v.snap()
}

func (v *imageViewer) reset() {
	v.scale.Set(1)
	v.x.Set(0)
	v.y.Set(0)
}

func (v *imageViewer) rotate(by int) {
	v.quarter.Update(func(q int) int { return q + by })
	v.reset()
}

func (v *imageViewer) zoomTo(fit ui.Rect, scale, ax, ay float32) {
	scale = min(max(scale, 1), viewerMaxScale)
	cx, cy := fit.X+fit.W/2, fit.Y+fit.H/2
	ratio := scale / v.scale.Peek()
	v.x.Set(ax - cx - ratio*(ax-cx-v.x.Peek()))
	v.y.Set(ay - cy - ratio*(ay-cy-v.y.Peek()))
	v.scale.Set(scale)
	v.clampPan(fit)
	v.snap()
}

func (v *imageViewer) clampPan(fit ui.Rect) {
	scale := v.scale.Peek()
	vp := v.viewport.Peek()
	axis := func(at, center, size, view float32) float32 {
		scaled := size * scale
		if scaled <= view {
			return 0
		}
		return min(max(at, view-center-scaled/2), scaled/2-center)
	}
	v.x.Set(axis(v.x.Peek(), fit.X+fit.W/2, fit.W, vp.W))
	v.y.Set(axis(v.y.Peek(), fit.Y+fit.H/2, fit.H, vp.H))
}

func (v *imageViewer) dragBy(dx, dy float32) {
	v.x.Set(v.x.Peek() + dx)
	v.y.Set(v.y.Peek() + dy)
	v.clampPan(v.fitPeek())
	v.snap()
	v.pendingClick.Set(false)
}

func (v *imageViewer) onScreenPeek() ui.Rect {
	fit := v.fitPeek()
	scale := v.scale.Peek()
	effW, effH := fit.W*scale, fit.H*scale
	vp := v.viewport.Peek()
	return ui.Rect{X: vp.W/2 + v.x.Peek() - effW/2, Y: vp.H/2 + v.y.Peek() - effH/2, W: effW, H: effH}
}

func (v *imageViewer) clickAt(x, y float32) {
	if !v.open.Peek() {
		return
	}
	onImage := v.onScreenPeek().Contains(ui.Point{X: x, Y: y})
	switch {
	case !onImage:
		v.close()
	case v.pendingClick.Peek():
		v.pendingClick.Set(false)
		v.cancelPending()
		if v.scale.Peek() > 1.01 {
			v.reset()
			return
		}
		fit := v.fitPeek()
		nw, _ := naturalSize(v.itemAt(v.index.Peek()).src, v.quarter.Peek())
		v.zoomTo(fit, max(2, nw/fit.W), x, y)
	default:
		v.pendingClick.Set(true)
		v.cancelPending()
		v.cancelClick = v.c.After(doubleClickHold, func() {
			if v.disposed || !v.pendingClick.Peek() {
				return
			}
			v.pendingClick.Set(false)
			if v.scale.Peek() <= 1.01 {
				v.close()
			}
		})
	}
}

// build shows the overlay while the viewer is shown, its exit playing as it closes.
func (v *imageViewer) build() {
	ui.OnCleanup(func() {
		v.disposed = true
		v.cancelPending()
	})
	ui.Show(func() bool { return v.shown.Get() }, func() {
		ui.OnCleanup(v.cancelPending)
		ui.Overlay(func() { v.overlay() })
	})
}

func (v *imageViewer) overlay() {
	layer := ui.Box().Modal().Role(ui.RoleDialog)
	layer.Style(
		s.Position(s.Absolute),
		s.Left(0), s.Top(0), s.Right(0), s.Bottom(0),
		s.Cursor(s.CursorDefault),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Background(tk.BgLayout.Alpha(0.9 * v.fade.Get()))
		}),
	)
	layerSize := layer.Size()
	ui.Watch(func() ui.Size { return layerSize.Get() }, func(sz, _ ui.Size) {
		v.viewport.Set(ui.Rect{W: sz.Width, H: sz.Height})
	})

	pressed := false
	dragged := false
	var startX, startY, lastX, lastY float32
	layer.OnPointer(func(ev ui.PointerEvent) {
		switch ev.Kind {
		case ui.PointerPress:
			if ev.Button != 0 {
				return
			}
			pressed = true
			dragged = false
			startX, startY = ev.X, ev.Y
			lastX, lastY = ev.X, ev.Y
		case ui.PointerMove:
			if !pressed || !v.open.Peek() {
				return
			}
			if !dragged && math.Hypot(float64(ev.X-startX), float64(ev.Y-startY)) > 4 {
				dragged = true
			}
			dx, dy := ev.X-lastX, ev.Y-lastY
			lastX, lastY = ev.X, ev.Y
			if dx != 0 || dy != 0 {
				prevX, prevY := v.x.Peek(), v.y.Peek()
				v.dragBy(dx, dy)
				if v.x.Peek() != prevX || v.y.Peek() != prevY {
					dragged = true
				}
			}
		case ui.PointerCancel:
			pressed = false
			dragged = false
		case ui.PointerRelease:
			if !pressed || ev.Button != 0 {
				return
			}
			wasDragged := dragged
			pressed = false
			dragged = false
			if !wasDragged {
				v.clickAt(ev.X, ev.Y)
			}
		}
	})
	layer.OnScroll(func(ev ui.ScrollEvent) bool {
		if !v.open.Peek() {
			return false
		}
		v.zoomTo(v.fitPeek(), v.scale.Peek()*float32(math.Exp(float64(-ev.DY*wheelSensitivity))), ev.X, ev.Y)
		return true
	})
	layer.OnPinch(func(ev ui.Pinch) {
		if !v.open.Peek() {
			return
		}
		v.zoomTo(v.fitPeek(), v.scale.Peek()*ev.Scale, ev.X, ev.Y)
	})
	layer.OverlayShortcut(0, ui.KeyEscape, func() {
		if !v.open.Peek() {
			return
		}
		if v.scale.Peek() > 1.01 {
			v.reset()
		} else {
			v.close()
		}
	})
	layer.OverlayShortcut(0, ui.KeyLeft, func() {
		if v.open.Peek() && v.index.Peek() > 0 {
			v.showIndex(v.index.Peek() - 1)
		}
	})
	layer.OverlayShortcut(0, ui.KeyRight, func() {
		if v.open.Peek() && v.index.Peek() < len(v.items)-1 {
			v.showIndex(v.index.Peek() + 1)
		}
	})

	layer.Children(func() {
		ui.Image(func() ui.ImageSource { return v.itemAtTracked(v.index.Get()).src }).
			Fit(ui.Cover).
			Label(l10n.Bind("imagePreview")).
			IgnoreInput(true).
			Style(
				s.Position(s.Absolute),
				s.Dynamic(func() s.Attr { return v.imageAttrs() }),
			)
		holder := ui.Box()
		holder.Style(
			s.Position(s.Absolute),
			s.Left(0), s.Top(0), s.Right(0), s.Bottom(0),
			s.Opacity(func() float32 { return v.chromeA.Get() }),
		)
		holder.IgnoreInput(func() bool { return v.chromeA.Get() == 0 })
		holder.Children(func() { v.chromeControls() })
	})
}

func (v *imageViewer) imageAttrs() s.Attr {
	shown := lerpRect(v.from.Get(), v.finalRect(), v.progress.Get())
	arrival := v.arrival.Get()
	k := switchFromScale + (1-switchFromScale)*arrival
	return s.Of(
		s.Left(shown.X),
		s.Top(shown.Y),
		s.Width(shown.W),
		s.Height(shown.H),
		s.Rotate(v.turn.Get()),
		s.Scale(k),
		s.Opacity(min(1, arrival*2)),
	)
}

func (v *imageViewer) finalRect() ui.Rect {
	w, h := v.width.Get(), v.height.Get()
	vp := v.viewport.Get()
	if vp.W <= 0 {
		return v.from.Get()
	}
	return ui.Rect{X: vp.W/2 + v.offX.Get() - w/2, Y: vp.H/2 + v.offY.Get() - h/2, W: w, H: h}
}

func lerpRect(a, b ui.Rect, t float32) ui.Rect {
	l := func(x, y float32) float32 { return x + (y-x)*t }
	return ui.Rect{X: l(a.X, b.X), Y: l(a.Y, b.Y), W: l(a.W, b.W), H: l(a.H, b.H)}
}

func b2f(b bool) float32 {
	if b {
		return 1
	}
	return 0
}
