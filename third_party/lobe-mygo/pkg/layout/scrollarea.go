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

// ScrollArea scrolls content in a box with Lobe UI's scroll bars: thin thumbs inset from the edges
// that show while the content scrolls and while the pointer is over the box, and scroll the
// content as they are dragged. Give the returned box its size.
func ScrollArea(p ScrollAreaProps, content func()) ui.Element {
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
