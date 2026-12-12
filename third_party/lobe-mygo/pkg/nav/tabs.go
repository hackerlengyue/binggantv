package nav

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/rtl"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type TabsVariant int

const (
	TabsRounded TabsVariant = iota
	TabsSquare
	TabsPoint
)

type TabItem struct {
	// Label is the tab's text.
	Label string
	// LabelText, when not nil, supplies the text in place of Label, following what it reads.
	LabelText func() string
	// Icon shows before the label.
	Icon *ui.SVG
	// Disabled dims the tab and keeps it from being chosen.
	Disabled bool
	// DisabledWhen supplies the tab's disabled state in place of Disabled, following what it
	// reads; either keeps the tab from being chosen.
	DisabledWhen func() bool
}

type TabsProps struct {
	// Items are the tabs, in order.
	Items []TabItem
	// Variant picks the look: Rounded slides a raised pill in a layout-colored track, Square
	// underlines the chosen tab in the primary color, Point puts a dot under it.
	Variant TabsVariant
	// Size sets the tab height (26, 32 or 36), padding and font size.
	Size theme.Size
	// Vertical stacks the tabs in a column beside the panel.
	Vertical bool
	// Scrollable scrolls horizontal tabs that are wider than the room they
	// have, with the wheel turned up and down, a touchpad's swipe, the
	// pointer dragging the strip and the scroll bar, and keeps the tab
	// with the keyboard focus in view. Vertical tabs ignore it.
	Scrollable bool
	// ScrollState, with Scrollable, keeps where the strip is scrolled in
	// the app's state, to read it or scroll it; the strip keeps its own
	// otherwise.
	ScrollState *ui.ScrollState
}

type tabsMatch struct{ selected *ui.Signal[int] }

var (
	tabSlide = 240 * time.Millisecond
	tabPress = ui.Animation{Duration: 120 * time.Millisecond, Ease: motion.EaseOut}
)

// tabLabel returns the tab's text, following LabelText when it is given.
func tabLabel(it TabItem) func() string {
	if it.LabelText != nil {
		return it.LabelText
	}
	return func() string { return it.Label }
}

// tabDisabled returns the tab's disabled state, following DisabledWhen when it is given.
func tabDisabled(it TabItem) func() bool {
	if it.DisabledWhen == nil {
		return func() bool { return it.Disabled }
	}
	return func() bool { return it.Disabled || it.DisabledWhen() }
}

// Tabs shows p.Items as tabs of which *selected is the chosen one, with an indicator that slides
// to the tab chosen, and the chosen tab's panel below them, or beside them when Vertical. panel
// builds the content of tab i; nil shows the tabs alone.
func Tabs(selected *ui.Signal[int], p TabsProps, panel func(i int)) ui.Element {
	return tabs(selected, p, panel, nil)
}

// tabs is Tabs, telling observe of the tabs it made, when not nil: the tests reach the List
// TabsBase gives through it, whose OnChange a tab's click runs as the plain tabs' click does.
func tabs(selected *ui.Signal[int], p TabsProps, panel func(i int), observe func(*ui.TabsParts)) ui.Element {
	height, padding, fontSize := float32(32), float32(12), float32(13)
	switch p.Size {
	case theme.Small:
		height, padding, fontSize = 26, 10, 12
	case theme.Large:
		height, padding, fontSize = 36, 16, 14
	}

	var root ui.Element
	if p.Vertical {
		root = ui.Row().Style(s.AlignSelf(s.Stretch), s.Align(s.Start))
	} else {
		root = ui.Column().Style(s.AlignSelf(s.Stretch))
	}
	slide := ui.Animate(&ui.Transition{
		Animation: ui.Animation{Duration: tabSlide, Ease: motion.EaseOut},
		Match:     tabsMatch{selected},
	})
	var parts *ui.TabsParts
	root.Children(func() {
		dir := rtl.Track()
		if p.Scrollable && !p.Vertical {
			state := p.ScrollState
			if state == nil {
				state = ui.NewScrollState()
			}
			strip := ui.ScrollView().Style(
				s.Width(s.Fill),
				s.Direction(s.Horizontal),
				s.Overflow(s.ScrollX),
			)
			strip.TrackScroll(state)
			layout.BindHorizontalWheel(strip, state)
			pan := layout.NewDragPan(layout.DragPanOptions{
				Axis:        layout.PanAxisHorizontal,
				ScrollState: state,
			})
			pan.Attach(strip)
			strip.Children(func() {
				parts = tabsRow(selected, p, dir, height, padding, fontSize, slide, pan, true)
			})
		} else {
			parts = tabsRow(selected, p, dir, height, padding, fontSize, slide, nil, false)
		}
		if panel != nil {
			ui.DynamicOn(func() int {
				i := selected.Get()
				if i < 0 || i >= len(p.Items) {
					return -1
				}
				return i
			}, func(i int) {
				if i < 0 {
					return
				}
				body := ui.Column().Role(ui.RoleTabPanel).Style(s.Grow(1), s.MinWidth(0))
				if p.Vertical {
					body.Style(s.PaddingStart(12))
				} else {
					body.Style(s.Padding(12, 0, 0, 0))
				}
				body.Children(func() { panel(i) })
			})
		}
	})
	if observe != nil && parts != nil {
		observe(parts)
	}
	return root
}

// tabsRow makes the tabs in the current parent: the list TabsBase gives,
// styled as p says, and the tabs in it. scrolled says the list is in a
// strip that scrolls sideways, so it is as wide as its tabs and the
// wheel and the pointer pan it; pan binds what drags the strip, and each
// tab guards its click with it.
func tabsRow(selected *ui.Signal[int], p TabsProps, dir *ui.Signal[bool], height, padding, fontSize float32, slide s.Attr, pan *layout.DragPan, scrolled bool) *ui.TabsParts {
	tabs := ui.TabsBase(selected)
	list := tabs.List
	list.Style(s.Gap(2))
	if !scrolled {
		list.Style(s.MaxWidth(s.Percent(100)))
	}
	if p.Vertical {
		list.Style(s.Direction(s.Vertical), s.Align(s.Stretch))
	} else {
		list.Style(s.Direction(s.Horizontal), s.Align(s.Center), s.AlignSelf(s.Start))
	}
	switch p.Variant {
	case TabsRounded:
		list.Style(
			s.Padding(3),
			s.Gap(4),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.Radius(tk.BorderRadiusLG), s.Background(tk.BgLayout))
			}),
		)
		if p.Vertical {
			list.Style(s.AlignSelf(s.Stretch))
		}
	case TabsSquare:
		list.Style(s.Gap(16), theme.Style(func(tk *theme.Tokens) s.Attr {
			if p.Vertical {
				// The seam runs down the side the tabs end on: right to left, their left.
				x := float32(-1)
				if dir.Get() {
					x = 1
				}
				return s.Shadow(s.BoxShadow{X: x, Color: tk.BorderSecondary, Inset: true})
			}
			return s.Shadow(s.BoxShadow{Y: -1, Color: tk.BorderSecondary, Inset: true})
		}))
	}
	list.Children(func() {
		for i, it := range p.Items {
			label, disabled := tabLabel(it), tabDisabled(it)
			tab := tabs.Tab()
			tab.Label(label)
			tab.Disabled(disabled).DimDisabled(false)
			tab.Style(
				s.Direction(s.Horizontal),
				s.Gap(6),
				s.Align(s.Center),
				s.Justify(s.Center),
				s.FontSize(fontSize),
				s.FontWeight(s.Medium),
				s.NoShrink(true),
				s.MaxWidth(s.Percent(100)),
				s.Disabled(s.Cursor(s.CursorNotAllowed)),
				ui.Animate(&ui.Transition{Animation: tabPress, Colors: true, Pose: true}),
				theme.Style(func(tk *theme.Tokens) s.Attr {
					attrs := []s.Attr{}
					if p.Variant != TabsSquare {
						attrs = append(attrs, s.Radius(tk.BorderRadius))
					}
					if disabled() {
						attrs = append(attrs,
							s.TextColor(tk.TextDisabled),
							s.Cursor(s.CursorNotAllowed),
						)
						return s.Of(attrs...)
					}
					attrs = append(attrs,
						s.TextColor(tk.TextSecondary),
						s.Cursor(s.CursorPointer),
					)
					if selected.Get() == i {
						attrs = append(attrs, s.TextColor(tk.Primary))
					}
					attrs = append(attrs,
						s.Hover(s.TextColor(tk.Text)),
						s.Pressed(s.Scale(0.98)),
					)
					return s.Of(attrs...)
				}),
			)
			switch p.Variant {
			case TabsSquare:
				tab.Style(s.PaddingY(8))
			case TabsPoint:
				tab.Style(s.Padding(8, padding, 14, padding))
			default:
				tab.Style(s.Height(height), s.PaddingX(padding))
			}
			if pan != nil {
				// A press on the tab comes to it, not to the strip around
				// it: bind the drag, and guard the click the tab runs, so
				// that a drag that started here chooses nothing. The choice
				// is TabsBase's own, through the list: its OnChange hears it
				// as the plain tabs' click has it.
				pan.Attach(tab)
				tab.OnClick(pan.GuardClick(func() {
					if disabled() || selected.Peek() == i {
						return
					}
					selected.Set(i)
					list.SetChanged()
				}))
				tab.OnFocus(func(in bool) {
					// The keyboard walked to a tab the strip had scrolled
					// out of view: bring it back. A press focuses what it
					// pressed too, and must leave the strip where it is.
					if in && tab.FocusVisible() {
						tab.ScrollIntoView(ui.ScrollIntoViewOptions{})
					}
				})
			}
			tab.Children(func() {
				ui.Show(func() bool { return selected.Get() == i }, func() {
					tabIndicator(p.Variant, p.Vertical, slide)
				})
				if it.Icon != nil {
					ui.Icon(it.Icon).Style(s.FontSize(fontSize + 2))
				}
				ui.Text(label).Style(s.SingleLine(true), s.MinWidth(0)).TooltipTruncated()
			})
		}
	})
	return tabs
}

func tabIndicator(v TabsVariant, vertical bool, slide s.Attr) {
	ind := ui.Box()
	ind.IgnoreInput(true)
	ind.Style(s.Position(s.Absolute), s.ZIndex(-1), slide)
	switch v {
	case TabsSquare:
		ind.Style(theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.Primary) }))
		if vertical {
			ind.Style(s.Top(0), s.Bottom(0), s.InsetEnd(0), s.Width(2))
		} else {
			ind.Style(s.Left(0), s.Right(0), s.Bottom(0), s.Height(2))
		}
	case TabsPoint:
		ind.Style(
			s.Width(5), s.Height(5), s.Bottom(6),
			s.Left(s.Percent(50)), s.Margin(0, 0, 0, -2.5),
			s.Radius(2.5),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.Primary) }),
		)
	default:
		ind.Style(
			s.Top(0), s.Left(0), s.Right(0), s.Bottom(0),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.Radius(tk.BorderRadius), s.Background(tk.BgElevated))
			}),
		)
		theme.Elevate(ind, theme.BoxShadowTertiary)
	}
}
