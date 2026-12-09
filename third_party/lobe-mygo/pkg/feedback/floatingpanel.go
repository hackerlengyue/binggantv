package feedback

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/rtl"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type FloatingPanelPlacement int

const (
	FloatingBottomRight FloatingPanelPlacement = iota
	FloatingBottomLeft
	FloatingTopRight
	FloatingTopLeft
)

type FloatingPanelProps struct {
	// Title shows in the header and names the panel.
	Title string
	// Actions builds buttons in the header before the close button, 4 DIPs apart.
	Actions func()
	// Footer builds a row under the content, over a line.
	Footer func()
	// Placement is the corner of the window the panel sits in.
	Placement FloatingPanelPlacement
	// Offset is how far in from the corner it sits: 8 DIPs when zero.
	Offset float32
	// Width is the panel's width, at most the window's less 32: 640 DIPs when zero.
	Width float32
	// Height is the panel's height: as tall as its content when zero, at most the window's less
	// 32.
	Height float32
	// MinWidth and MinHeight bound the size a drag gives it: 320 and 180 DIPs when zero.
	MinWidth, MinHeight float32
	// MaxWidth and MaxHeight bound the size a drag gives it: the window's less 16 when zero.
	MaxWidth, MaxHeight float32
	// NoResize leaves out the edges that resize it. Those facing away from its corner do.
	NoResize bool
	// NoClose leaves out the close button.
	NoClose bool
	// NoKeyboard keeps Escape from closing it.
	NoKeyboard bool
	// NoOutsideClose keeps a press outside it from closing it.
	NoOutsideClose bool
	// Mask dims the window behind the panel and takes its presses.
	Mask bool
	// OnResize gets the size a drag gives it, as it changes.
	OnResize func(width, height float32)
}

type floatEdge struct {
	// start and end are the free edge across the line: at its start, or its end.
	start, end  bool
	top, bottom bool
}

type floatState struct {
	pressing       bool
	startW, startH float32
	pressAt        ui.Point
	// pressDir is the direction the drag began in: the free edge dragged is
	// the other one after a flip, and its pointer x turns the other way.
	pressDir ui.Direction
}

var floatShown = ui.Animation{Duration: 200 * time.Millisecond, Ease: motion.SoftEase}

func (pl FloatingPanelPlacement) top() bool {
	return pl == FloatingTopLeft || pl == FloatingTopRight
}

func (pl FloatingPanelPlacement) left() bool {
	return pl == FloatingTopLeft || pl == FloatingBottomLeft
}

// floatEdges returns the edges facing away from the panel's corner: its top or bottom, and its
// end or start of the line.
func floatEdges(pl FloatingPanelPlacement) []floatEdge {
	v := floatEdge{top: true}
	if pl.top() {
		v = floatEdge{bottom: true}
	}
	// The panel sits at the line's start (pl.left()): its free edge is the end. At the line's
	// end, the free edge is the start.
	h := floatEdge{start: true}
	if pl.left() {
		h = floatEdge{end: true}
	}
	return []floatEdge{v, h, {start: h.start, end: h.end, top: v.top, bottom: v.bottom}}
}

// FloatingPanel shows content in a panel floating at a corner of the window while open is true,
// beside the page rather than over it: the page stays usable, and a press on it, Escape or the
// close button sets open to false. Its free edges resize it.
func FloatingPanel(open *ui.Signal[bool], p FloatingPanelProps, content func()) {
	if open == nil {
		return
	}
	shown := ui.AnimateTo(func() float32 {
		if open.Get() {
			return 1
		}
		return 0
	}, floatShown)
	resizedW := ui.NewSignal(float32(0))
	resizedH := ui.NewSignal(float32(0))
	offset := p.Offset
	if offset <= 0 {
		offset = 8
	}
	far := max(0, 32-offset)
	// The panel's corner follows the element it is called in, not the window:
	// an overlay layer resolves its own logical sides from the window's
	// direction alone, which misses a root.Direction override around the
	// panel's anchor.
	dir := rtl.Track()

	showCond := func() bool { return open.Get() || shown.Get() > 0 }
	if p.Mask {
		// Masked panels mount strictly while open.Get() is true so closing pops
		// layerModal and restores focus on the first closed frame, while frame's
		// Opacity Enter/Exit fades the entire mask and panel subtree smoothly
		// without double-mask darkening on reopen.
		showCond = open.Get
	}

	ui.Show(showCond, func() {
		ui.Overlay(func() {
			frame := ui.Column()
			// Give the frame the direction the panel's anchor reads in, so that
			// its logical sides — the corner's padding and align, the resize
			// handles — resolve as the anchor does, whatever the layer's
			// window-level direction. Follow the direction as it changes.
			frame.Direction(rtl.Of(dir.Peek()))
			ui.Watch(dir.Get, func(rightToLeft, _ bool) {
				frame.Direction(rtl.Of(rightToLeft))
			})
			frame.Style(s.Position(s.Absolute), s.Left(0), s.Right(0), s.Top(0), s.Bottom(0))
			if p.Mask {
				frame.Style(
					ui.Animate(&ui.Transition{Animation: floatShown, Opacity: true}),
					s.Enter(s.Opacity(0)),
					s.Exit(s.Opacity(0)),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Background(tk.BgMask)
					}),
				)
			} else {
				frame.PassThrough(true)
			}
			if p.Placement.top() {
				frame.Style(s.Padding(offset, 0, far, 0), s.Justify(s.Start))
			} else {
				frame.Style(s.Padding(far, 0, offset, 0), s.Justify(s.End))
			}
			if p.Placement.left() {
				frame.Style(s.PaddingStart(offset), s.PaddingEnd(far), s.Align(s.Start))
			} else {
				frame.Style(s.PaddingStart(far), s.PaddingEnd(offset), s.Align(s.End))
			}
			frame.Children(func() {
				floatBody(frame, open, shown, resizedW, resizedH, p, dir, content)
			})
			if p.Mask {
				// A masking panel takes the window as a dialog does while open:
				// the focus moves into it and Tab, window shortcuts, and
				// assistive technology stay out of what it dims.
				frame.Modal()
			}
		})
	})
}

func floatBody(frame ui.Element, open *ui.Signal[bool], shown *ui.Animated, resizedW, resizedH *ui.Signal[float32], p FloatingPanelProps, dir *ui.Signal[bool], content func()) {
	minW, minH := orDefault(p.MinWidth, 320), orDefault(p.MinHeight, 180)
	rise := float32(12)
	origin := float32(1)
	if p.Placement.top() {
		rise, origin = -12, 0
	}
	panel := ui.Column().Role(ui.RoleDialog)
	if p.Title != "" {
		panel.Label(p.Title)
	}
	panel.Style(
		s.Width(orDefault(p.Width, 640)),
		s.MaxWidth(s.Percent(100)),
		s.MaxHeight(s.Percent(100)),
		s.MinWidth(minW),
		s.MinHeight(minH),
		s.Dynamic(func() s.Attr {
			if resizedW.Get() > 0 {
				return s.Of(s.Width(resizedW.Get()), s.Height(resizedH.Get()))
			}
			if p.Height > 0 {
				return s.Height(p.Height)
			}
			return s.Attr{}
		}),
	)
	if p.Mask {
		panel.Style(
			s.Dynamic(func() s.Attr {
				v := shown.Get()
				scale := 0.98 + 0.02*v
				originX := float32(1)
				if p.Placement.left() != dir.Get() {
					originX = 0
				}
				return s.Of(
					s.Origin(originX, origin),
					s.Scale(scale),
					s.Translate(0, rise*(1-v)),
				)
			}),
		)
	} else {
		panel.Style(
			s.Dynamic(func() s.Attr {
				v := shown.Get()
				scale := 0.98 + 0.02*v
				// The panel grows from its own corner: the start one when it sits at the line's
				// start, the other side right to left.
				originX := float32(1)
				if p.Placement.left() != dir.Get() {
					originX = 0
				}
				return s.Of(
					s.Origin(originX, origin),
					s.Scale(scale),
					s.Translate(0, rise*(1-v)),
					s.Opacity(v),
				)
			}),
		)
		panel.IgnoreInput(func() bool { return !open.Get() })
	}
	if !p.NoKeyboard {
		// An overlay's shortcut, not the window's: Escape goes to the topmost
		// overlay first, so a menu or popover inside the panel closes before
		// the panel does.
		panel.OverlayShortcut(0, ui.KeyEscape, func() {
			if open.Peek() {
				open.Set(false)
			}
		})
	}
	if !p.NoOutsideClose {
		panel.OnPressOutside(func() {
			if open.Peek() {
				open.Set(false)
			}
		})
	}
	panel.Children(func() {
		ui.Column().Style(
			s.Width(s.Fill),
			s.Height(s.Fill),
			s.Radius(12),
			s.Overflow(s.Clip),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(
					s.Background(tk.BgElevated),
					s.TextColor(tk.Text),
					s.FontSize(tk.FontSize),
				)
			}),
		).Children(func() {
			floatHeader(open, p)
			ui.ScrollView().Style(s.Grow(1), s.Shrink(1)).Children(content)
			if p.Footer != nil {
				ui.Row().Style(
					s.NoShrink(true),
					s.Gap(8),
					s.Padding(12, 16),
					s.Align(s.Center),
					s.Justify(s.End),
					s.BorderWidth(1, 0, 0, 0),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.BorderColor(tk.BorderSecondary) }),
				).Children(p.Footer)
			}
		})
		if !p.NoResize {
			floatResize(panel, frame, resizedW, resizedH, minW, minH, p, dir)
		}
	})
	theme.Elevate(panel, theme.BoxShadowSecondary)
}

func floatHeader(open *ui.Signal[bool], p FloatingPanelProps) {
	ui.Row().Style(
		s.NoShrink(true),
		s.MinHeight(48),
		s.Padding(8, 16),
		s.Gap(8),
		s.Align(s.Center),
		s.Justify(s.SpaceBetween),
		s.BorderWidth(0, 0, 1, 0),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.BorderColor(tk.BorderSecondary) }),
	).Children(func() {
		ui.Text(p.Title).Style(
			s.FontSize(14),
			s.FontWeight(s.Semibold),
			s.SingleLine(true),
			s.Grow(1),
			s.Basis(0),
		)
		ui.Row().Style(s.NoShrink(true), s.Gap(4), s.Align(s.Center), s.MarginEnd(-4)).Children(func() {
			if p.Actions != nil {
				p.Actions()
			}
			if !p.NoClose {
				close := dialogClose(16)
				close.OnClick(func() { open.Set(false) })
			}
		})
	})
}

func floatResize(panel, frame ui.Element, resizedW, resizedH *ui.Signal[float32], minW, minH float32, p FloatingPanelProps, dir *ui.Signal[bool]) {
	// leftAt reports whether the free edge is the physical left, which right to left is the
	// other one: the pointer's x does not mirror, and the edges it drags are physical.
	leftAt := func(e floatEdge) bool { return e.start != dir.Peek() }
	// leftTracked reads the same in a binding, which follows the direction.
	leftTracked := func(e floatEdge) bool { return e.start != dir.Get() }
	st := &floatState{}
	for _, e := range floatEdges(p.Placement) {
		handle := ui.Box()
		handle.Style(s.Position(s.Absolute), s.ZIndex(1))
		corner := (e.start || e.end) && (e.top || e.bottom)
		switch {
		case corner:
			handle.Style(s.Width(16), s.Height(16))
			if e.start {
				handle.Style(s.InsetStart(-5))
			} else {
				handle.Style(s.InsetEnd(-5))
			}
			if e.top {
				handle.Style(s.Top(-5))
			} else {
				handle.Style(s.Bottom(-5))
			}
			handle.Style(s.Dynamic(func() s.Attr {
				if leftTracked(e) == e.top {
					return s.Cursor(s.CursorResizeNWSE)
				}
				return s.Cursor(s.CursorResizeNESW)
			}))
		case e.top || e.bottom:
			handle.Style(s.Left(16), s.Right(16), s.Height(8), s.Cursor(s.CursorResizeNS))
			if e.top {
				handle.Style(s.Top(-4))
			} else {
				handle.Style(s.Bottom(-4))
			}
		default:
			handle.Style(s.Top(16), s.Bottom(16), s.Width(8), s.Cursor(s.CursorResizeEW))
			if e.start {
				handle.Style(s.InsetStart(-4))
			} else {
				handle.Style(s.InsetEnd(-4))
			}
		}
		pressed := ui.NewSignal(false)
		handle.OnPointer(func(ev ui.PointerEvent) {
			if ev.Button != 0 {
				return
			}
			switch ev.Kind {
			case ui.PointerPress:
				b := panel.Bounds()
				st.pressing, st.startW, st.startH, st.pressAt = true, b.W, b.H, ev.Window
				st.pressDir = rtl.Of(dir.Peek())
				pressed.Set(true)
			case ui.PointerMove:
				if !st.pressing {
					return
				}
				if rtl.Of(dir.Peek()) != st.pressDir {
					// The direction flipped under the pointer: the free edge
					// dragged is the other physical one now, and its pointer x
					// turns the other way, so the width would jump. End the
					// drag where it is; the next press starts a new one.
					st.pressing = false
					pressed.Set(false)
					return
				}
				dx, dy := ev.Window.X-st.pressAt.X, ev.Window.Y-st.pressAt.Y
				nw, nh := st.startW, st.startH
				if e.start || e.end {
					if leftAt(e) {
						nw -= dx
					} else {
						nw += dx
					}
				}
				switch {
				case e.top:
					nh -= dy
				case e.bottom:
					nh += dy
				}
				window := frame.Bounds()
				maxW, maxH := orDefault(p.MaxWidth, window.W-16), orDefault(p.MaxHeight, window.H-16)
				nw = clampFloat(nw, minW, max(minW, maxW))
				nh = clampFloat(nh, minH, max(minH, maxH))
				resizedW.Set(nw)
				resizedH.Set(nh)
				if p.OnResize != nil {
					p.OnResize(nw, nh)
				}
			case ui.PointerRelease, ui.PointerCancel:
				st.pressing = false
				pressed.Set(false)
			}
		})
		if !corner {
			hovered := ui.NewSignal(false)
			handle.OnHover(func(in bool) { hovered.Set(in) })
			lit := ui.AnimateTo(func() float32 {
				if pressed.Get() || hovered.Get() {
					return 0.55
				}
				return 0
			}, ui.Animation{Duration: 120 * time.Millisecond, Ease: ui.Linear})
			handle.Children(func() {
				line := ui.Box().IgnoreInput(true)
				line.Style(
					s.Position(s.Absolute),
					s.Radius(999),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Background(tk.Primary.Alpha(lit.Get()))
					}),
				)
				switch {
				case e.top:
					line.Style(s.Left(0), s.Right(0), s.Top(3), s.Height(2))
				case e.bottom:
					line.Style(s.Left(0), s.Right(0), s.Bottom(3), s.Height(2))
				case e.start:
					line.Style(s.Top(0), s.Bottom(0), s.InsetStart(3), s.Width(2))
				default:
					line.Style(s.Top(0), s.Bottom(0), s.InsetEnd(3), s.Width(2))
				}
			})
		}
	}
}

func orDefault(v, fallback float32) float32 {
	if v > 0 {
		return v
	}
	return fallback
}

func clampFloat(v, lo, hi float32) float32 {
	if v != v {
		// NaN would stay NaN through min and max, and poison the size: take the smallest.
		return lo
	}
	return min(max(v, lo), hi)
}
