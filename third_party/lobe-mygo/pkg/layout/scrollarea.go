package layout

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type ScrollDirection int

const (
	Vertical ScrollDirection = iota
	Horizontal
	Both
)

type ScrollAreaProps struct {
	// Direction is the axis, or both, the content scrolls along.
	Direction ScrollDirection
	// Fade fades the content out over 40 DIPs toward each edge it can scroll toward, and not toward
	// an edge it is scrolled to.
	Fade bool
	// State, if set, keeps the scroll position in the app's state, to read it or scroll by setting
	// it; the area keeps its own otherwise.
	State *ui.ScrollState
}

const fadeSize = 40

// ScrollAreaOption tunes a ScrollArea: how the mouse reaches what it
// scrolls, along with the wheel and the scroll bars.
type ScrollAreaOption func(*scrollAreaOptions)

type scrollAreaOptions struct {
	horizontalWheel bool
	dragPan         bool
}

// WithHorizontalWheel scrolls a horizontal ScrollArea sideways as the
// wheel turns up and down, as a mouse without a horizontal wheel does:
// a vertical turn maps to the same distance across, with no modifier
// held. A wheel turned sideways, Shift, Ctrl, Alt or Super with the
// wheel, and a touchpad's own scrolls are left as they are. A Vertical
// or Both ScrollArea ignores it.
func WithHorizontalWheel(on bool) ScrollAreaOption {
	return func(o *scrollAreaOptions) { o.horizontalWheel = on }
}

// WithDragPan pans what the ScrollArea scrolls by dragging it with the
// primary mouse button, along its Direction: a press that moves less
// than a few DIPs stays a click. It binds the drag to the scrolling box
// itself, which hears a press over content that takes none; content that
// takes presses, as rows with OnClick, must bind a DragPan of its own to
// each row and guard its click (DragPan.GuardClick).
func WithDragPan(on bool) ScrollAreaOption {
	return func(o *scrollAreaOptions) { o.dragPan = on }
}

// ScrollArea scrolls content in a box with Lobe UI's scroll bars: thin thumbs inset from the edges
// that show while the content scrolls and while the pointer is over the box, and scroll the
// content as they are dragged. Give the returned box its size.
func ScrollArea(p ScrollAreaProps, content func(), options ...ScrollAreaOption) ui.Element {
	var opts scrollAreaOptions
	for _, o := range options {
		if o != nil {
			o(&opts)
		}
	}
	root := ui.Box().Style(s.Width(s.Fill), s.Height(s.Fill))
	state := p.State
	if state == nil {
		state = ui.NewScrollState()
	}
	root.Children(func() {
		scroll := ui.ScrollView().Style(s.Width(s.Fill), s.Height(s.Fill))
		switch p.Direction {
		case Horizontal:
			scroll.Style(s.Direction(s.Horizontal), s.Overflow(s.ScrollX))
		case Both:
			scroll.Style(s.Overflow(s.ScrollBoth))
		}
		scroll.TrackScroll(state)
		if opts.horizontalWheel && p.Direction == Horizontal {
			BindHorizontalWheel(scroll, state)
		}
		if opts.dragPan {
			axis := PanAxisVertical
			switch p.Direction {
			case Horizontal:
				axis = PanAxisHorizontal
			case Both:
				axis = PanAxisBoth
			}
			NewDragPan(DragPanOptions{Axis: axis, ScrollState: state}).Attach(scroll)
		}
		scroll.Children(content)
		if p.Fade {
			size := scroll.Size()
			ui.Effect(func() {
				scroll.Mask(fadeMasks(p.Direction, size.Get().Width, size.Get().Height, state)...)
			})
		}
	})
	return root
}

// fadeMasks returns the layers that fade content out over fadeSize DIPs toward each edge it can
// scroll toward.
func fadeMasks(d ScrollDirection, width, height float32, state *ui.ScrollState) []ui.Mask {
	vertical := fadeGradient(180, height, state.Y(), state.MaxY()-state.Y())
	horizontal := fadeGradient(90, width, state.X(), state.MaxX()-state.X())
	switch d {
	case Horizontal:
		return []ui.Mask{{Image: horizontal}}
	case Both:
		return []ui.Mask{
			{Image: vertical, Composite: ui.MaskIntersect},
			{Image: horizontal},
		}
	default:
		return []ui.Mask{{Image: vertical}}
	}
}

// fadeGradient is a gradient masking black along the edges content can scroll toward, before DIPs
// from the start and after DIPs from the end, of a length-long axis.
func fadeGradient(angle, length, before, after float32) ui.LinearGradient {
	black := s.RGB(0, 0, 0)
	if length <= 0 {
		return ui.LinearGradient{From: black, To: black}
	}
	fade := min(float32(fadeSize), length/2)
	start := min(fade, max(before, 0)) / length
	end := 1 - min(fade, max(after, 0))/length
	return ui.LinearGradient{Angle: angle, Stops: []ui.GradientStop{
		{Color: s.Transparent, At: 0}, {Color: black, At: start}, {Color: black, At: end}, {Color: s.Transparent, At: 1},
	}}
}
