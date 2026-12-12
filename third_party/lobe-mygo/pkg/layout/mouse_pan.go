package layout

import (
	"reflect"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/rtl"
)

// Mouse reach for scroll strips and lists: the wheel turned up and down
// over a strip that scrolls only sideways, and the pointer dragging what
// scrolls, without the press clicking what it started on.

// PanAxis is the axis, or the axes, a DragPan pans along.
type PanAxis int

const (
	// PanAxisHorizontal pans sideways: a strip of dates, cards or tabs.
	PanAxisHorizontal PanAxis = iota
	// PanAxisVertical pans up and down: a list's or a feed's body.
	PanAxisVertical
	// PanAxisBoth pans along either axis: a canvas.
	PanAxisBoth
)

// DefaultDragPanThreshold is how far the pointer moves, in DIPs, before a
// DragPan pans: a press that moves less stays a click.
const DefaultDragPanThreshold float32 = 6

// DragPanOptions are how a DragPan pans, and where it scrolls.
type DragPanOptions struct {
	// Axis is the direction the drag pans along; the zero value is
	// PanAxisHorizontal.
	Axis PanAxis
	// Threshold is how far the pointer moves along Axis, in DIPs, before
	// the drag pans. Zero or less is DefaultDragPanThreshold.
	Threshold float32
	// ScrollState, if set, takes where the drag scrolls: each move
	// scrolls the container the state is bound to (TrackScroll), as a
	// touchpad's swipe does. The state may be at a container that the
	// DragPan's element is inside, as a strip's ScrollArea.
	ScrollState *ui.ScrollState
	// OnScroll, if set, hears each move's scroll too, for what scrolls
	// without a ScrollState, as a List's rows scroll by it: dx is the
	// distance across, positive toward the end (right, or left right to
	// left), and dy the distance down, positive downward. Each call is
	// the move's part alone: what it tells adds up to where the drag has
	// scrolled from the press.
	//
	//	pan := layout.NewDragPan(layout.DragPanOptions{
	//		Axis:     layout.PanAxisVertical,
	//		OnScroll: func(dx, dy float32) { list.ScrollBy(dy) },
	//	})
	OnScroll func(dx, dy float32)
}

// DragPan pans a scrollable element by dragging it with the primary mouse
// button: the content follows the pointer once it moves past Threshold
// along Axis, and the press that panned clicks nothing, even when the
// pointer comes back over the button it started on before it is let go. A
// press that moves less than Threshold stays an ordinary click. Right to
// left, the drag pans toward the logical end the same way: dragging the
// content right scrolls on, as it reveals what lies further left.
//
// A press moves along one axis before the other after it crosses
// Threshold: a move mostly across a vertical drag's axis, or mostly up
// and down a horizontal one's, never starts it, and neither does the
// rest of that press, however it turns afterwards.
//
// An ancestor's OnPointer alone does not hear a press that starts on a
// button inside it: MyGo gives the press to the innermost element that
// takes presses. Bind the DragPan to each target the press may start on,
// as each tab or row, and guard the click each target runs with
// GuardClick:
//
//	pan := layout.NewDragPan(layout.DragPanOptions{
//		Axis:        layout.PanAxisHorizontal,
//		ScrollState: state,
//	})
//	row := layout.ScrollArea(...)
//	pan.Attach(card).OnClick(pan.GuardClick(choose))
type DragPan struct {
	o DragPanOptions
	// pressing says the primary button went down on a target and has not
	// been let go; panning says it has moved past the threshold and pans.
	pressing, panning bool
	// disqualified says the press moved past the threshold on the other
	// axis first: it stays a click, however far it goes along Axis after.
	disqualified bool
	// suppressClick holds the press that panned, for the click the
	// release runs, which GuardClick swallows. The release arms it
	// wherever it lands, as MyGo clicks the element pressed for a release
	// over what it holds out of its box too; a release that runs no click
	// clears it in the posted turn, so a key later is not swallowed.
	suppressClick bool
	// suppressSeq numbers the arming of suppressClick, so that the clear
	// posted for one release does not drop a later release's latch.
	suppressSeq uint64
	// start is where the press went down, and last where the pointer was
	// last seen, both in the window's DIPs, so that what moves the target
	// under the pointer, as the scroll does, does not move the drag.
	start, last ui.Point
	// origin is where ScrollState was scrolled as the press went down.
	origin ui.Point
	// active is the element the press went down on, whose cleanup alone
	// may drop the drag, and rtl whether it lays out right to left.
	active ui.Element
	rtl    bool
}

// NewDragPan returns a DragPan panning as o says.
func NewDragPan(o DragPanOptions) *DragPan {
	if o.Threshold <= 0 {
		o.Threshold = DefaultDragPanThreshold
	}
	return &DragPan{o: o}
}

// Attach binds the drag to el, the element a press may start on, and
// returns it: the element must take the press itself, as a button or a
// row with an OnClick, not a box around one. Attaching the same DragPan
// to each such target shares one drag between them, and one going away
// while another is dragged drops nothing.
func (d *DragPan) Attach(el ui.Element) ui.Element {
	if d == nil || !el.Valid() {
		return el
	}
	rightToLeft := rtl.Track()
	el.OnPointer(func(ev ui.PointerEvent) { d.pointer(ev, el, rightToLeft) })
	// A key comes in a turn of its own, after the release's click: a
	// latch still armed then was left by a release that ran no click,
	// and must not swallow this key's activation.
	el.OnKey(func(ui.KeyEvent) bool {
		d.suppressClick = false
		return false
	})
	ui.OnCleanup(func() {
		if d.active == el {
			d.cancel()
		}
	})
	return el
}

// BindTarget is Attach by another name: the element the press starts on,
// which the drag is wired onto.
func (d *DragPan) BindTarget(el ui.Element) ui.Element { return d.Attach(el) }

// GuardClick wraps fn, the click of an element the drag is attached to,
// in what swallows the click of a release that panned. An element whose
// click is not guarded clicks when a drag that started on it is let go
// over it again.
func (d *DragPan) GuardClick(fn func()) func() {
	if d == nil {
		return fn
	}
	return func() {
		if d.suppressClick {
			d.suppressClick = false
			return
		}
		if fn != nil {
			fn()
		}
	}
}

// Dragging reports whether the press in progress pans: a target lifted
// as it is dragged can follow it.
func (d *DragPan) Dragging() bool { return d != nil && d.panning }

// pointer follows the presses, moves and releases of the pointer on a
// target, el, made where rightToLeft says whether it lays out right to
// left.
func (d *DragPan) pointer(ev ui.PointerEvent, el ui.Element, rightToLeft *ui.Signal[bool]) {
	// A finger pans what scrolls by itself; the mouse and the pen drag.
	if ev.Pointer == ui.PointerTouch || ev.Button != 0 {
		return
	}
	switch ev.Kind {
	case ui.PointerPress:
		// A press starts afresh: a click the last drag's release did not
		// run, as it was let go outside its target, is not this press's.
		d.pressing, d.panning, d.disqualified, d.suppressClick = true, false, false, false
		d.active = el
		d.rtl = rightToLeft.Peek()
		d.start, d.last = ev.Window, ev.Window
		if d.o.ScrollState != nil {
			d.origin = ui.Point{X: d.o.ScrollState.X(), Y: d.o.ScrollState.Y()}
		}
	case ui.PointerMove:
		if !d.pressing || d.disqualified {
			return
		}
		dx, dy := ev.Window.X-d.start.X, ev.Window.Y-d.start.Y
		if !d.panning {
			switch d.beyond(dx, dy) {
			case panWait:
				return
			case panDisqualified:
				d.disqualified = true
				return
			}
			d.panning = true
		}
		d.scroll(dx, dy, ev.Window)
		d.last = ev.Window
	case ui.PointerRelease:
		if !d.pressing {
			return
		}
		panning := d.panning
		d.pressing, d.panning = false, false
		// The release runs the click of the element it pressed now, right
		// after this, wherever over that element or what it holds out of
		// its box it landed: arm the swallow for it. A release that runs no
		// click, as one let go elsewhere, clears the latch once this turn
		// of events is done, so a key later activates the element as it
		// should: MyGo runs posted functions after the release's click.
		d.suppressClick = panning
		d.active = ui.Element{}
		if panning {
			d.suppressSeq++
			seq := d.suppressSeq
			ui.Current().Post(func() {
				if d.suppressSeq == seq {
					d.suppressClick = false
				}
			})
		}
	case ui.PointerCancel:
		d.cancel()
	}
}

// panDecision is what a move from a press means to a DragPan.
type panDecision uint8

const (
	// panWait: the move is not far enough along either axis to decide.
	panWait panDecision = iota
	// panStart: the move crossed the threshold along the drag's axis, and
	// no further along the other, so the drag pans from here.
	panStart
	// panDisqualified: the move crossed the threshold on the other axis
	// first, or further, so this press is a drag of that axis alone.
	panDisqualified
)

// beyond decides from a pointer moved (dx, dy) from the press whether it
// starts the drag along its axes. A horizontal drag needs the move across
// to reach the threshold, and no less across than down; a vertical one the
// same the other way. A move past the threshold on the other axis first
// disqualifies the press, so that a later turn along Axis starts nothing.
func (d *DragPan) beyond(dx, dy float32) panDecision {
	t := d.o.Threshold
	adx, ady := absFloat(dx), absFloat(dy)
	switch d.o.Axis {
	case PanAxisHorizontal:
		if ady >= t && ady > adx {
			return panDisqualified
		}
		if adx >= t && adx >= ady {
			return panStart
		}
	case PanAxisVertical:
		if adx >= t && adx > ady {
			return panDisqualified
		}
		if ady >= t && ady >= adx {
			return panStart
		}
	default:
		if adx*adx+ady*ady >= t*t {
			return panStart
		}
	}
	return panWait
}

// scroll pans by a pointer moved (dx, dy) from the press to at: the
// content follows the pointer, so the scroll goes the other way. Right to
// left, X counts from the right, so the pointer's right scrolls on toward
// the end: the move across adds up where it would subtract left to right.
func (d *DragPan) scroll(dx, dy float32, at ui.Point) {
	alongX := d.o.Axis == PanAxisHorizontal || d.o.Axis == PanAxisBoth
	alongY := d.o.Axis == PanAxisVertical || d.o.Axis == PanAxisBoth
	incX, incY := d.last.X-at.X, d.last.Y-at.Y
	if !alongX {
		incX = 0
	}
	if !alongY {
		incY = 0
	}
	if d.rtl {
		incX = -incX
	}
	if state := d.o.ScrollState; state != nil {
		x, y := state.X(), state.Y()
		if alongX {
			if d.rtl {
				x = d.origin.X + dx
			} else {
				x = d.origin.X - dx
			}
		}
		if alongY {
			y = d.origin.Y - dy
		}
		state.ScrollTo(x, y)
	}
	if d.o.OnScroll != nil {
		d.o.OnScroll(incX, incY)
	}
}

// cancel drops the drag, and the click it would have swallowed, as the
// system takes the press away or the target goes.
func (d *DragPan) cancel() {
	d.pressing, d.panning, d.disqualified, d.suppressClick = false, false, false, false
	d.active = ui.Element{}
}

func absFloat(f float32) float32 {
	if f < 0 {
		return -f
	}
	return f
}

// BindHorizontalWheel maps the wheel turned up and down, without a
// modifier, over el to sideways scrolling on state: the strip that scrolls
// only sideways, with no horizontal wheel of its own and no touchpad,
// still scrolls with a mouse. A wheel turned sideways (DX), a wheel with
// Shift, Ctrl, Alt or Super held, a touchpad's precise scrolls and the
// momentum they keep on with after the fingers leave are left to the
// window, as are turns with nothing across to scroll: an ancestor that
// scrolls up and down hears them, as it would over any other content.
//
// Bind it to the scrolling element itself: el hears the wheel over what
// it holds, before the scroll containers around it, and the vertical turn
// it maps is taken, not left to them.
func BindHorizontalWheel(el ui.Element, state *ui.ScrollState) ui.Element {
	if state == nil {
		return el
	}
	wheel := &horizontalWheel{state: state}
	return el.OnScroll(wheel.take)
}

// horizontalWheel is the wheel BindHorizontalWheel binds, kept as long as
// the element: the turns of one frame add up, where ScrollTo read twice
// with the last frame's X would have the second overwrite the first.
type horizontalWheel struct {
	state *ui.ScrollState
	// target is where the wheel has scrolled to, which shows in the next
	// frame, and wrote the X its last turn asked ScrollTo for. A turn
	// starts from target while the state still holds that ask, from the
	// state's X once a frame presented it, and from wherever another hand
	// scrolled since, as a programmatic ScrollTo between turns does.
	target   float32
	wrote    float32
	tracking bool
}

// take hears one turn, and reports whether it scrolled the strip.
func (w *horizontalWheel) take(ev ui.ScrollEvent) bool {
	if !horizontalWheelTakes(ev) {
		return false
	}
	maxX := w.state.MaxX()
	if maxX <= 0 {
		return false
	}
	at, pending := pendingScroll(w.state)
	x, y := at.X, at.Y
	if !pending {
		x, y = w.state.X(), w.state.Y()
	}
	if !w.tracking || !pending || x != w.wrote {
		// A ScrollTo past either end is the end it asks for, as
		// ScrollTo(math.MaxFloat32) is: clamp it before the turn adds to
		// it, or a turn back from MaxFloat32 would stay at MaxFloat32,
		// which no turn shortens.
		w.target = min(max(x, 0), maxX)
		w.tracking = true
	}
	w.target = min(max(w.target+ev.DY, 0), maxX)
	w.state.ScrollTo(w.target, y)
	w.wrote = w.target
	return true
}

// pendingScroll returns where the state's ScrollTo asks to scroll, which
// shows in X and Y only once a frame presents it, and whether one is
// waiting. ScrollState keeps that ask unexported; without it, a
// programmatic ScrollTo between two turns of one frame would be
// overwritten by the turn after it, which would start under the wheel's
// own ask instead. A ScrollState that keeps it otherwise, or not at all,
// reports none, and the wheel starts from X and Y as it did.
func pendingScroll(s *ui.ScrollState) (ui.Point, bool) {
	v := reflect.ValueOf(s)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return ui.Point{}, false
	}
	v = v.Elem()
	want, at := v.FieldByName("want"), v.FieldByName("wantAt")
	if want.Kind() != reflect.Bool || !want.Bool() ||
		at.Kind() != reflect.Array || at.Len() != 2 {
		return ui.Point{}, false
	}
	switch at.Index(0).Kind() {
	case reflect.Float32, reflect.Float64:
		return ui.Point{
			X: float32(at.Index(0).Float()),
			Y: float32(at.Index(1).Float()),
		}, true
	}
	return ui.Point{}, false
}

// horizontalWheelTakes reports whether a wheel turned up and down maps to
// sideways scrolling: a mouse's notched wheel, without a modifier, that
// turns up and down alone. A touchpad's precise scrolls, the momentum
// they keep on with, a wheel turned sideways and a wheel with Shift,
// Ctrl, Alt or Super held are left to the window and the containers of
// its ancestors.
func horizontalWheelTakes(ev ui.ScrollEvent) bool {
	if ev.Precise || ev.Momentum || ev.DX != 0 || ev.DY == 0 {
		return false
	}
	return ev.Mods&(ui.Shift|ui.Ctrl|ui.Alt|ui.Super) == 0
}
