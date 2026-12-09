package layout

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

// Placement is the edge of its container a DraggablePanel sits at; it resizes from the edge
// opposite.
type Placement int

const (
	Right Placement = iota
	Left
	Top
	Bottom
)

type DraggablePanelProps struct {
	// Placement is the edge the panel sits at.
	Placement Placement
	// MinSize and MaxSize bound the size a drag gives it; a MaxSize of zero sets no bound.
	MinSize, MaxSize float32
	// CollapseThreshold collapses the panel when a drag leaves it this size or smaller, and keeps
	// the size it had before the drag to expand to; zero never collapses it by dragging.
	CollapseThreshold float32
	// NoToggle hides the button on the seam that collapses and expands the panel.
	NoToggle bool
	// NoBorder leaves the seam undrawn at rest, as Lobe UI's showBorder false: it still lights while
	// hovered and resized.
	NoBorder bool
}

var (
	panelResize = ui.Animation{Duration: 250 * time.Millisecond, Ease: motion.EaseOut}
	seamFade    = ui.Animation{Duration: 160 * time.Millisecond, Ease: motion.EaseOut}
)

var seamTransition = ui.Animate(&ui.Transition{Animation: seamFade, Colors: true})

// DraggablePanel shows content in a panel at an edge of its container, size DIPs wide (or tall at
// Top and Bottom) while expanded is true. Dragging the seam on its inner edge resizes it; the
// button on the seam collapses and expands it, and the content keeps its size and slides out with
// the inner edge.
func DraggablePanel(size *ui.Signal[float32], expanded *ui.Signal[bool], p DraggablePanelProps, content func()) ui.Element {
	horizontal := p.Placement == Right || p.Placement == Left
	dragging := ui.NewSignal(false)
	pressAt := ui.NewSignal(ui.Point{})
	startSize := ui.NewSignal(float32(0))
	rawSize := ui.NewSignal(float32(0))
	seamHover := ui.NewSignal(false)
	rootHover := ui.NewSignal(false)
	toggleHover := ui.NewSignal(false)

	current := ui.AnimateTo(func() float32 {
		if expanded.Get() {
			return size.Get()
		}
		return 0
	}, panelResize)

	root := ui.Box().Style(s.NoShrink(true), s.AlignSelf(s.Stretch), s.ZIndex(1))
	root.OnHover(rootHover.Set)
	if horizontal {
		root.Style(s.Width(func() float32 { return current.Get() }))
	} else {
		root.Style(s.Height(func() float32 { return current.Get() }))
	}

	root.Children(func() {
		ui.Box().Style(s.Width(s.Fill), s.Height(s.Fill), s.Overflow(s.Clip)).Children(func() {
			body := ui.Column().Style(s.Position(s.Absolute))
			body.Style(panelBodyStyle(p.Placement, size)...)
			body.Children(content)
		})

		seam := ui.Box()
		seam.Style(s.Position(s.Absolute))
		seam.Style(panelEdge(p.Placement, -4, 8)...)
		seam.Role(ui.RoleSeparator)
		seam.Label(l10n.Bind("panelResize"))
		if horizontal {
			seam.Style(s.Cursor(s.CursorResizeColumn))
		} else {
			seam.Style(s.Cursor(s.CursorResizeRow))
		}
		seam.OnHover(seamHover.Set)
		seam.OnPointer(func(ev ui.PointerEvent) {
			panelDrag(ev, p, size, expanded, dragging, pressAt, startSize, rawSize, current)
		})

		line := ui.Box().Style(s.Position(s.Absolute), seamTransition).IgnoreInput(true)
		line.Style(panelEdge(p.Placement, 0, 1)...)
		line.Style(theme.Style(func(tk *theme.Tokens) s.Attr {
			bg := tk.BorderSecondary
			if p.NoBorder {
				bg = tk.BorderSecondary.Alpha(0)
			}
			switch {
			case dragging.Get():
				return s.Background(tk.Primary)
			case seamHover.Get():
				return s.Background(tk.Fill)
			}
			return s.Background(bg)
		}))

		if !p.NoToggle {
			panelToggle(p, expanded, rootHover, toggleHover)
		}
	})
	return root
}

// panelBodyStyle places the content at the panel's edge, as wide or as tall as the size the app
// keeps, so that it keeps its size and slides out as the panel collapses.
func panelBodyStyle(placement Placement, size *ui.Signal[float32]) []s.Attr {
	width := func() float32 { return size.Get() }
	switch placement {
	case Left:
		return []s.Attr{s.Top(0), s.Bottom(0), s.Right(0), s.Width(width)}
	case Top:
		return []s.Attr{s.Left(0), s.Right(0), s.Bottom(0), s.Height(width)}
	case Bottom:
		return []s.Attr{s.Left(0), s.Right(0), s.Top(0), s.Height(width)}
	default:
		return []s.Attr{s.Top(0), s.Bottom(0), s.Left(0), s.Width(width)}
	}
}

// panelEdge places an element on the seam of the placement's edge: offset DIPs from it, thickness
// DIPs wide or tall.
func panelEdge(placement Placement, offset, thickness float32) []s.Attr {
	switch placement {
	case Left:
		return []s.Attr{s.Top(0), s.Bottom(0), s.Right(offset), s.Width(thickness)}
	case Top:
		return []s.Attr{s.Left(0), s.Right(0), s.Bottom(offset), s.Height(thickness)}
	case Bottom:
		return []s.Attr{s.Left(0), s.Right(0), s.Top(offset), s.Height(thickness)}
	default:
		return []s.Attr{s.Top(0), s.Bottom(0), s.Left(offset), s.Width(thickness)}
	}
}

// panelDrag follows the pointer dragging the seam: it resizes the panel, and lets go of it
// collapsed when the drag left it within CollapseThreshold.
func panelDrag(ev ui.PointerEvent, p DraggablePanelProps, size *ui.Signal[float32], expanded *ui.Signal[bool],
	dragging *ui.Signal[bool], pressAt *ui.Signal[ui.Point], startSize, rawSize *ui.Signal[float32], current *ui.Animated) {
	switch ev.Kind {
	case ui.PointerPress:
		if ev.Button != 0 {
			return
		}
		dragging.Set(true)
		pressAt.Set(ev.Window)
		startSize.Set(size.Peek())
		rawSize.Set(size.Peek())
	case ui.PointerMove:
		if !dragging.Peek() {
			return
		}
		at := pressAt.Peek()
		dx, dy := ev.Window.X-at.X, ev.Window.Y-at.Y
		raw := startSize.Peek()
		switch p.Placement {
		case Right:
			raw -= dx
		case Left:
			raw += dx
		case Bottom:
			raw -= dy
		case Top:
			raw += dy
		}
		rawSize.Set(raw)
		w := max(raw, p.MinSize)
		if p.MaxSize > 0 {
			w = min(w, p.MaxSize)
		}
		size.Set(w)
		if expanded.Peek() {
			current.Jump(w)
		} else {
			current.Jump(0)
		}
	case ui.PointerRelease:
		if ev.Button != 0 || !dragging.Peek() {
			return
		}
		dragging.Set(false)
		if p.CollapseThreshold > 0 && rawSize.Peek() <= p.CollapseThreshold {
			size.Set(startSize.Peek())
			expanded.Set(false)
		}
	case ui.PointerCancel:
		if !dragging.Peek() {
			return
		}
		dragging.Set(false)
		size.Set(startSize.Peek())
	}
}

// panelToggle is the button on the panel's seam, which collapses and expands it.
func panelToggle(p DraggablePanelProps, expanded *ui.Signal[bool], rootHover, toggleHover *ui.Signal[bool]) {
	b := ui.ButtonBase()
	b.Style(
		s.Position(s.Absolute),
		s.Radius(8),
		s.Cursor(s.CursorPointer),
		seamTransition,
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(
				s.Background(tk.BgContainer),
				s.BorderWidth(1),
				s.BorderColor(tk.BorderSecondary),
				s.TextColor(tk.TextTertiary),
				s.Hover(s.TextColor(tk.TextSecondary)),
			)
		}),
		s.Dynamic(func() s.Attr {
			offset := float32(-8)
			if !expanded.Get() {
				offset = -16
			}
			switch p.Placement {
			case Left:
				return s.Of(s.Right(offset), s.Top(s.Percent(50)), s.TranslatePercent(0, -50), s.Width(16), s.Height(40))
			case Top:
				return s.Of(s.Bottom(offset), s.Left(s.Percent(50)), s.TranslatePercent(-50, 0), s.Width(40), s.Height(16))
			case Bottom:
				return s.Of(s.Top(offset), s.Left(s.Percent(50)), s.TranslatePercent(-50, 0), s.Width(40), s.Height(16))
			default:
				return s.Of(s.Left(offset), s.Top(s.Percent(50)), s.TranslatePercent(0, -50), s.Width(16), s.Height(40))
			}
		}),
	)
	c := ui.Current()
	b.Label(func() string {
		if expanded.Get() {
			return l10n.TextOf(c, "panelCollapse")
		}
		return l10n.TextOf(c, "panelExpand")
	})
	b.Expanded(expanded.Get)
	b.OnHover(toggleHover.Set)
	b.OnClick(func() { expanded.Set(!expanded.Peek()) })

	shown := ui.AnimateTo(func() float32 {
		if !expanded.Get() || rootHover.Get() || toggleHover.Get() || b.FocusVisible() {
			return 1
		}
		return 0
	}, seamFade)
	b.PassThrough(func() bool { return shown.Get() == 0 && !b.FocusVisible() })
	b.Style(s.Opacity(shown.Get))

	b.Children(func() {
		ui.DynamicOn(func() bool { return expanded.Get() }, func(open bool) {
			ui.Icon(collapseIcon(p.Placement, open)).IgnoreInput(true).Style(s.FontSize(12))
		})
	})
}

func collapseIcon(placement Placement, expanded bool) *ui.SVG {
	toward := map[Placement]func() *ui.SVG{
		Right: lucide.ChevronRight, Left: lucide.ChevronLeft, Top: lucide.ChevronUp, Bottom: lucide.ChevronDown,
	}
	away := map[Placement]func() *ui.SVG{
		Right: lucide.ChevronLeft, Left: lucide.ChevronRight, Top: lucide.ChevronDown, Bottom: lucide.ChevronUp,
	}
	if expanded {
		return toward[placement]()
	}
	return away[placement]()
}
