package nav

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/rtl"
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
	root.Children(func() {
		dir := rtl.Track()
		tabs := ui.TabsBase(selected)
		list := tabs.List
		list.Style(s.Gap(2), s.MaxWidth(s.Percent(100)))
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
	return root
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
