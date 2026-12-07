package feedback

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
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
	left, right, top, bottom bool
}

type floatState struct {
	pressing       bool
	startW, startH float32
	pressAt        ui.Point
}

var floatShown = ui.Animation{Duration: 200 * time.Millisecond, Ease: motion.SoftEase}

func (pl FloatingPanelPlacement) top() bool {
	return pl == FloatingTopLeft || pl == FloatingTopRight
}

func (pl FloatingPanelPlacement) left() bool {
	return pl == FloatingTopLeft || pl == FloatingBottomLeft
}

func floatEdges(pl FloatingPanelPlacement) []floatEdge {
	v, h := floatEdge{top: true}, floatEdge{left: true}
	if pl.top() {
		v = floatEdge{bottom: true}
	}
	if pl.left() {
		h = floatEdge{right: true}
	}
	return []floatEdge{v, h, {left: h.left, right: h.right, top: v.top, bottom: v.bottom}}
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

	ui.Show(func() bool { return open.Get() || shown.Get() > 0 }, func() {
		ui.Overlay(func() {
			if p.Mask {
				mask := ui.Box()
				mask.Style(
					s.Position(s.Absolute),
					s.Left(0),
					s.Right(0),
					s.Top(0),
					s.Bottom(0),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Background(tk.BgMask.Alpha(shown.Get()))
					}),
				)
				mask.IgnoreInput(func() bool { return !open.Get() })
				if !p.NoOutsideClose {
					mask.OnClick(func() { open.Set(false) })
				}
			}
			frame := ui.Column()
			frame.Style(s.Position(s.Absolute), s.Left(0), s.Right(0), s.Top(0), s.Bottom(0))
			frame.PassThrough(true)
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
				floatBody(frame, open, shown, resizedW, resizedH, p, content)
			})
		})
		if !p.NoKeyboard {
			ui.Shortcut(0, ui.KeyEscape, func() {
				if open.Peek() {
					open.Set(false)
				}
			})
		}
	})
}

func floatBody(frame ui.Element, open *ui.Signal[bool], shown *ui.Animated, resizedW, resizedH *ui.Signal[float32], p FloatingPanelProps, content func()) {
	minW, minH := orDefault(p.MinWidth, 320), orDefault(p.MinHeight, 180)
	rise := float32(12)
	origin := float32(1)
	if p.Placement.top() {
		rise, origin = -12, 0
	}
	panel := ui.Column().Role(ui.RoleDialog).Label(p.Title)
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
		s.Dynamic(func() s.Attr {
			v := shown.Get()
			scale := 0.98 + 0.02*v
			return s.Of(
				s.Origin(1, origin),
				s.Scale(scale),
				s.Translate(0, rise*(1-v)),
				s.Opacity(v),
			)
		}),
	)
	panel.IgnoreInput(func() bool { return !open.Get() })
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
			floatResize(panel, frame, resizedW, resizedH, minW, minH, p)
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

func floatResize(panel, frame ui.Element, resizedW, resizedH *ui.Signal[float32], minW, minH float32, p FloatingPanelProps) {
	st := &floatState{}
	for _, e := range floatEdges(p.Placement) {
		handle := ui.Box()
		handle.Style(s.Position(s.Absolute), s.ZIndex(1))
		corner := (e.left || e.right) && (e.top || e.bottom)
		switch {
		case corner:
			handle.Style(s.Width(16), s.Height(16))
			if e.left {
				handle.Style(s.Left(-5))
			} else {
				handle.Style(s.Right(-5))
			}
			if e.top {
				handle.Style(s.Top(-5))
			} else {
				handle.Style(s.Bottom(-5))
			}
			if e.left == e.top {
				handle.Style(s.Cursor(s.CursorResizeNWSE))
			} else {
				handle.Style(s.Cursor(s.CursorResizeNESW))
			}
		case e.top || e.bottom:
			handle.Style(s.Left(16), s.Right(16), s.Height(8), s.Cursor(s.CursorResizeNS))
			if e.top {
				handle.Style(s.Top(-4))
			} else {
				handle.Style(s.Bottom(-4))
			}
		default:
			handle.Style(s.Top(16), s.Bottom(16), s.Width(8), s.Cursor(s.CursorResizeEW))
			if e.left {
				handle.Style(s.Left(-4))
			} else {
				handle.Style(s.Right(-4))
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
				pressed.Set(true)
			case ui.PointerMove:
				if !st.pressing {
					return
				}
				dx, dy := ev.Window.X-st.pressAt.X, ev.Window.Y-st.pressAt.Y
				nw, nh := st.startW, st.startH
				switch {
				case e.left:
					nw -= dx
				case e.right:
					nw += dx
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
				case e.left:
					line.Style(s.Top(0), s.Bottom(0), s.Left(3), s.Width(2))
				default:
					line.Style(s.Top(0), s.Bottom(0), s.Right(3), s.Width(2))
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
	return min(max(v, lo), hi)
}
