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

// SideNavState tells a DraggableSideNav's content how the nav shows.
type SideNavState struct {
	// Expanded reports whether to build the expanded content: true from the moment the nav starts
	// expanding, and while it collapses until Collapse reaches 1.
	Expanded func() bool
	// Collapse goes from 0, expanded, to 1, collapsed, along with the width, as a drag moves it
	// too: give it to List's Collapse for the rows to slide into the rail.
	Collapse func() float32
	// RailWidth is the content's width when collapsed.
	RailWidth float32
}

type DraggableSideNavProps struct {
	// Header and Footer build the rows above and under the body.
	Header, Footer func(nav SideNavState)
	// Right puts the nav at the right edge, resizing from its left.
	Right bool
	// MinWidth is the collapsed width and the least a drag leaves: 64 DIPs when zero.
	MinWidth float32
	// MaxWidth bounds the width a drag gives it; zero sets no bound.
	MaxWidth float32
	// NoExpand keeps the nav from collapsing: no handle, and a drag only resizes it.
	NoExpand bool
	// NoResize leaves out the seam that resizes it.
	NoResize bool
	// NoBorder leaves out the line along its inner edge.
	NoBorder bool
	// NoHandle leaves out the tab on the inner edge that collapses and expands it.
	NoHandle bool
	// ShowHandleWhenCollapsed keeps the tab shown while collapsed, not only on hover.
	ShowHandleWhenCollapsed bool
	// HighlightHandle lights the resize seam in the primary color on hover.
	HighlightHandle bool
	// Background fills the nav: the layout background when zero.
	Background s.Color
}

const (
	sideNavCollapsed = 64
	sideNavExpanded  = 280
)

var (
	sideNavResize = ui.Animation{Duration: 300 * time.Millisecond, Ease: ui.CubicBezier(0.22, 1, 0.36, 1)}
	sideNavFade   = ui.Animation{Duration: 250 * time.Millisecond, Ease: ui.CubicBezier(0.22, 1, 0.36, 1)}
)

var sideNavSeamTransition = ui.Animate(&ui.Transition{Animation: sideNavFade, Colors: true})

// DraggableSideNav is an app's side navigation, width DIPs wide (280 when zero) while expanded is
// true and MinWidth wide while not. The tab on its inner edge toggles it; dragging that edge
// resizes it, and leaving it under a third of the way from MinWidth to width collapses it. body
// builds the content, told how the nav shows: on collapse the expanded content stays until the
// width is down, kept at its width and clipped.
func DraggableSideNav(width *ui.Signal[float32], expanded *ui.Signal[bool], p DraggableSideNavProps, body func(nav SideNavState)) ui.Element {
	minW := p.MinWidth
	if minW <= 0 {
		minW = sideNavCollapsed
	}
	var border float32
	if !p.NoBorder {
		border = 1
	}

	dragging := ui.NewSignal(false)
	pressAt := ui.NewSignal(ui.Point{})
	startWidth := ui.NewSignal(float32(0))
	rawWidth := ui.NewSignal(float32(0))
	seamHover := ui.NewSignal(false)
	rootHover := ui.NewSignal(false)
	handleHover := ui.NewSignal(false)

	fullWidth := func() float32 {
		if w := width.Get(); w > 0 {
			return w
		}
		return sideNavExpanded
	}
	collapseAt := func(w float32) float32 { return 1 - (w-minW)/max(fullWidth()-minW, 1) }

	clampW := func(v float32) float32 {
		v = max(v, minW)
		if p.MaxWidth > 0 {
			v = min(v, p.MaxWidth)
		}
		return v
	}

	current := ui.AnimateTo(func() float32 {
		if dragging.Get() {
			return clampW(rawWidth.Get())
		}
		if expanded.Get() {
			return fullWidth()
		}
		return minW
	}, sideNavResize)
	collapse := ui.AnimateTo(func() float32 {
		if dragging.Get() {
			return min(max(collapseAt(rawWidth.Get()), 0), 1)
		}
		if expanded.Get() {
			return 0
		}
		return 1
	}, sideNavResize)

	shown := func() bool { return expanded.Get() || (!dragging.Get() && collapse.Get() < 1) }
	contentWidth := func() float32 {
		if shown() {
			return fullWidth() - border
		}
		return minW - border
	}

	nav := SideNavState{
		Expanded:  shown,
		Collapse:  func() float32 { return collapse.Get() },
		RailWidth: minW - border,
	}

	root := ui.Box().Style(s.NoShrink(true), s.AlignSelf(s.Stretch), s.ZIndex(1))
	root.OnHover(rootHover.Set)
	root.Style(s.Width(func() float32 { return current.Get() }))

	root.Children(func() {
		frame := ui.Row().Style(
			s.Width(s.Fill),
			s.Height(s.Fill),
			s.Overflow(s.Clip),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				bg := p.Background
				if !bg.IsSet() {
					bg = tk.BgLayout
				}
				attrs := []s.Attr{s.Background(bg)}
				if !p.NoBorder {
					attrs = append(attrs, s.BorderWidth(0, 1, 0, 0), s.BorderColor(tk.BorderSecondary))
				}
				return s.Of(attrs...)
			}),
		)
		if p.Right && !p.NoBorder {
			frame.Style(s.BorderWidth(0, 0, 0, 1))
		}
		frame.Children(func() {
			// The content keeps the width of the state it shows while the nav animates, clipped
			// rather than squeezed, so its rows neither wrap nor ellipsize on the way.
			content := ui.Column().Style(s.AlignSelf(s.Stretch))
			content.Style(s.Dynamic(func() s.Attr {
				if dragging.Get() {
					return s.Grow(1)
				}
				return s.Width(contentWidth())
			}))
			if p.Right {
				content.Style(s.Dynamic(func() s.Attr {
					shift := min(0, current.Get()-border-contentWidth())
					return s.Margin(0, 0, 0, shift)
				}))
			}
			content.Children(func() {
				if p.Header != nil {
					ui.Column().Style(s.NoShrink(true)).Children(func() { p.Header(nav) })
				}
				ui.ScrollView().Style(s.Grow(1), s.Basis(0)).Children(func() { body(nav) })
				if p.Footer != nil {
					ui.Column().Style(s.NoShrink(true)).Children(func() { p.Footer(nav) })
				}
			})
		})

		if !p.NoResize {
			sideNavSeam(p, seamHover, dragging, pressAt, startWidth, rawWidth, width, expanded,
				fullWidth, clampW, collapseAt, current, collapse)
		}
		if !p.NoHandle && !p.NoExpand {
			sideNavHandle(p, expanded, rootHover, handleHover)
		}
	})
	return root
}

// sideNavSeam is the strip on the nav's inner edge that a drag resizes it by.
func sideNavSeam(p DraggableSideNavProps, seamHover *ui.Signal[bool], dragging *ui.Signal[bool],
	pressAt *ui.Signal[ui.Point], startWidth, rawWidth *ui.Signal[float32], width *ui.Signal[float32],
	expanded *ui.Signal[bool], fullWidth func() float32, clampW func(float32) float32, collapseAt func(float32) float32,
	current, collapse *ui.Animated) {
	seam := ui.Box().Style(s.Position(s.Absolute), s.Top(0), s.Bottom(0), s.Width(8), s.Cursor(s.CursorResizeColumn))
	if p.Right {
		seam.Style(s.Left(-4))
	} else {
		seam.Style(s.Right(-4))
	}
	seam.Role(ui.RoleSeparator)
	seam.Label(l10n.Bind("sideNavResize"))
	seam.OnHover(seamHover.Set)
	seam.OnPointer(func(ev ui.PointerEvent) {
		switch ev.Kind {
		case ui.PointerPress:
			if ev.Button != 0 {
				return
			}
			dragging.Set(true)
			pressAt.Set(ev.Window)
			startWidth.Set(current.Peek())
			rawWidth.Set(current.Peek())
		case ui.PointerMove:
			if !dragging.Peek() {
				return
			}
			dx := ev.Window.X - pressAt.Peek().X
			if p.Right {
				dx = -dx
			}
			raw := startWidth.Peek() + dx
			rawWidth.Set(raw)
			w := clampW(raw)
			current.Jump(w)
			collapse.Jump(min(max(collapseAt(w), 0), 1))
		case ui.PointerRelease:
			if ev.Button != 0 || !dragging.Peek() {
				return
			}
			dragging.Set(false)
			sideNavDrop(p, rawWidth.Peek(), width, expanded, fullWidth, clampW)
		case ui.PointerCancel:
			if !dragging.Peek() {
				return
			}
			dragging.Set(false)
			current.Jump(startWidth.Peek())
			collapse.Jump(collapseTarget(expanded))
		}
	})

	line := ui.Box().Style(s.Position(s.Absolute), s.Top(0), s.Bottom(0), sideNavSeamTransition).IgnoreInput(true)
	line.Style(s.Dynamic(func() s.Attr {
		thick := float32(2)
		if p.HighlightHandle && seamHover.Get() && !dragging.Get() {
			thick = 3
		}
		if p.Right {
			return s.Of(s.Left(-thick/2), s.Width(thick))
		}
		return s.Of(s.Right(-thick/2), s.Width(thick))
	}))
	line.Style(theme.Style(func(tk *theme.Tokens) s.Attr {
		lineColor := s.Transparent
		if p.HighlightHandle {
			switch {
			case dragging.Get():
				lineColor = tk.PrimaryActive
			case seamHover.Get():
				lineColor = tk.Primary
			}
		}
		return s.Background(lineColor)
	}))
}

// collapseTarget is where the nav's collapse goes at rest.
func collapseTarget(expanded *ui.Signal[bool]) float32 {
	if expanded.Get() {
		return 0
	}
	return 1
}

// sideNavDrop lets go of the seam: it keeps the width a drag gave it, and either stays expanded
// or collapses when the drag left it under a third of the way out.
func sideNavDrop(p DraggableSideNavProps, raw float32, width *ui.Signal[float32], expanded *ui.Signal[bool],
	fullWidth func() float32, clampW func(float32) float32) {
	w := clampW(raw)
	if p.NoExpand {
		width.Set(w)
		return
	}
	minW := sideNavCollapsedWidth(p)
	threshold := minW + (fullWidth()-minW)/3
	if raw <= minW || raw < threshold {
		expanded.Set(false)
		return
	}
	expanded.Set(true)
	width.Set(w)
}

func sideNavCollapsedWidth(p DraggableSideNavProps) float32 {
	if p.MinWidth <= 0 {
		return sideNavCollapsed
	}
	return p.MinWidth
}

// sideNavHandle is the tab on the nav's inner edge, which collapses and expands it.
func sideNavHandle(p DraggableSideNavProps, expanded *ui.Signal[bool], rootHover, handleHover *ui.Signal[bool]) {
	b := ui.ButtonBase()
	b.Style(
		s.Position(s.Absolute),
		s.Top(s.Percent(50)),
		s.TranslatePercent(0, -50),
		s.Width(16),
		s.Height(54),
		s.Cursor(s.CursorPointer),
		s.ZIndex(50),
		s.Radius(0, 8, 8, 0),
		s.BorderWidth(1, 1, 1, 0),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			bg := p.Background
			if !bg.IsSet() {
				bg = tk.BgLayout
			}
			return s.Of(
				s.Background(bg),
				s.BorderColor(tk.Border),
				s.TextColor(tk.TextTertiary),
				s.Hover(s.TextColor(tk.TextSecondary)),
				s.Pressed(s.TextColor(tk.Text), s.Scale(0.95)),
			)
		}),
	)
	if p.Right {
		b.Style(s.Left(-15), s.Radius(8, 0, 0, 8), s.BorderWidth(1, 0, 1, 1))
	} else {
		b.Style(s.Right(-15))
	}
	c := ui.Current()
	b.Label(func() string {
		if expanded.Get() {
			return l10n.TextOf(c, "sideNavCollapse")
		}
		return l10n.TextOf(c, "sideNavExpand")
	})
	b.Expanded(expanded.Get)
	b.OnHover(handleHover.Set)
	b.OnClick(func() { expanded.Set(!expanded.Peek()) })

	visible := ui.AnimateTo(func() float32 {
		if rootHover.Get() || handleHover.Get() || b.FocusVisible() || (!expanded.Get() && p.ShowHandleWhenCollapsed) {
			return 1
		}
		return 0
	}, sideNavFade)
	b.PassThrough(func() bool { return visible.Get() == 0 && !b.FocusVisible() })
	b.Style(s.Opacity(visible.Get))

	turn := ui.AnimateTo(func() float32 {
		if expanded.Get() {
			return 0
		}
		return 180
	}, ui.Animation{Duration: 200 * time.Millisecond, Ease: motion.EaseOut})

	icon := lucide.ChevronLeft()
	if p.Right {
		icon = lucide.ChevronRight()
	}
	b.Children(func() {
		ui.Icon(icon).IgnoreInput(true).Style(s.FontSize(16), s.Rotate(turn.Get))
	})
}
