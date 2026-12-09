package display

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type ListVariant int

const (
	ListBorderless ListVariant = iota
	ListFilled
	ListOutlined
)

type ListItem struct {
	// Key is what OnSelect reports when the item is clicked, and what Active names.
	Key string
	// Label is the item's text, on one line; Description shows under it in small type.
	Label, Description string
	// Icon shows before the label; Avatar, if set, builds what shows there instead.
	Icon   *ui.SVG
	Avatar func()
	// Extra shows small text at the end of the row.
	Extra string
	// Actions builds buttons that show at the end of the row while the pointer is on it or the
	// focus is in it.
	Actions func()
	// ShowAction keeps the Actions shown.
	ShowAction bool
	// Danger colors the item with the error color.
	Danger bool
	// Disabled dims the item and keeps it from being clicked.
	Disabled bool
	// Divider makes the item a line between groups; its other fields are ignored.
	Divider bool
}

type ListProps struct {
	// Items are the rows, in order.
	Items []ListItem
	// Active reports the Key of the row shown as chosen, followed as it changes; nil is none.
	Active func() string
	// OnSelect runs with the Key of a row clicked.
	OnSelect func(key string)
	// Variant picks the container: Filled tints it and Outlined borders it, both padded by 4.
	Variant ListVariant
	// Compact narrows the rows' side padding from 12 to 8.
	Compact bool
	// Collapse follows the rows, from 0 to 1, as they turn into squares centered in RailWidth
	// that show only their icon or avatar, as a side nav collapsing to a rail: give its progress
	// for the rows to slide along with its width.
	Collapse func() float32
	// RailWidth is the width the collapsed rows center in: the list's own when zero.
	RailWidth float32
}

var listTransition = &ui.Transition{
	Animation: ui.Animation{Duration: 150 * time.Millisecond, Ease: motion.EaseOut},
	Colors:    true,
}

// List shows rows of navigation or settings, each with an icon, a label, an optional description
// and extra text; OnSelect gets the Key of the row clicked.
func List(p ListProps) ui.Element {
	root := ui.Column()
	root.Style(s.Gap(2), s.AlignSelf(s.Stretch))
	switch p.Variant {
	case ListFilled:
		root.Style(s.Padding(4), theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(s.Radius(tk.BorderRadiusLG), s.Background(tk.FillQuaternary))
		}))
	case ListOutlined:
		root.Style(s.Padding(4), theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(s.Radius(tk.BorderRadiusLG), s.BorderWidth(1), s.BorderColor(tk.BorderSecondary))
		}))
	}
	root.Children(func() {
		for _, it := range p.Items {
			if it.Divider {
				ui.Box().Style(
					s.Height(1),
					s.Margin(4, 0),
					s.AlignSelf(s.Stretch),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BorderSecondary) }),
				)
				continue
			}
			listRow(root, it, p)
		}
	})
	return root
}

func listRow(root ui.Element, it ListItem, p ListProps) {
	active := func() bool { return p.Active != nil && p.Active() == it.Key }
	collapse := func() float32 {
		if p.Collapse == nil {
			return 0
		}
		return min(max(p.Collapse(), 0), 1)
	}
	pad := float32(12)
	if p.Compact {
		pad = 8
	}
	hover := ui.NewSignal(false)
	cell := ui.Box().Style(s.AlignSelf(s.Stretch))
	cell.OnHover(hover.Set)
	cell.Children(func() {
		row := ui.ButtonBase().Label(it.Label)
		row.Style(
			s.Direction(s.Horizontal),
			s.Gap(12),
			s.Align(s.Center),
			s.Justify(s.Start),
			s.MinHeight(32),
			s.PaddingY(6),
			s.PaddingX(pad),
			s.FontSize(14),
			s.AlignSelf(s.Stretch),
			s.Cursor(s.CursorPointer),
			s.Disabled(s.Opacity(0.45), s.Cursor(s.CursorNotAllowed)),
			ui.Animate(listTransition),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				isActive := active()
				if p.Active != nil {
					if isActive {
						row.Current(ui.CurrentItem)
					} else {
						row.Current(ui.CurrentNone)
					}
				}
				attrs := []s.Attr{}
				switch {
				case it.Disabled:
					attrs = append(attrs, s.TextColor(tk.TextSecondary))
				case isActive:
					attrs = append(attrs, s.TextColor(tk.Text), s.Background(tk.FillSecondary), s.Cursor(s.CursorPointer))
				default:
					attrs = append(attrs, s.TextColor(tk.TextSecondary),
						s.Hover(s.Background(tk.FillTertiary), s.TextColor(tk.Text), s.Cursor(s.CursorPointer)))
				}
				if it.Danger {
					attrs = append(attrs, s.TextColor(tk.Error))
				}
				attrs = append(attrs, s.Radius(tk.BorderRadius))
				return s.Of(attrs...)
			}),
		)
		row.Disabled(it.Disabled)
		row.OnClick(func() {
			if !it.Disabled && p.OnSelect != nil {
				p.OnSelect(it.Key)
			}
		})

		var lead ui.Element
		row.Children(func() {
			lead = ui.Row().Style(s.NoShrink(true))
			lead.Children(func() {
				switch {
				case it.Avatar != nil:
					it.Avatar()
				case it.Icon != nil:
					ui.Icon(it.Icon).Style(s.FontSize(16))
				}
			})
			text := ui.Column().Style(s.Gap(1), s.Grow(1), s.Basis(0), s.MinWidth(0), s.Overflow(s.Clip),
				s.Opacity(func() float32 { return 1 - collapse() }))
			text.Children(func() {
				ui.Text(it.Label).Style(
					s.SingleLine(true),
					s.FontWeight(func() s.Weight {
						if active() {
							return s.Medium
						}
						return s.Regular
					}),
				).TooltipTruncated()
				if it.Description != "" {
					ui.Text(it.Description).Style(
						s.SingleLine(true),
						s.FontSize(12),
						s.LineHeight(1.4),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
					).TooltipTruncated()
				}
			})
			if it.Extra != "" {
				extra := ui.Text(it.Extra).Style(
					s.FontSize(12),
					s.NoShrink(true),
					s.Opacity(func() float32 { return 1 - collapse() }),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
				)
				extra.Hidden(func() bool { return collapse() >= 1 })
			}
		})

		if p.Collapse != nil {
			rowSize, leadSize, rootSize := row.Size(), lead.Size(), root.Size()
			row.Style(s.Dynamic(func() s.Attr {
				k := collapse()
				sz := rowSize.Get()
				glyph := leadSize.Get().Width
				width := rootSize.Get().Width
				if k <= 0 || sz.Height <= 0 || glyph <= 0 || width <= 0 {
					return s.Attr{}
				}
				rail := p.RailWidth
				if rail <= 0 {
					rail = width
				}
				sq := sz.Height
				lerp := func(a, b float32) float32 { return a + (b-a)*k }
				return s.Of(
					s.AlignSelf(s.Start),
					s.Width(lerp(width, sq)),
					s.Gap(lerp(12, 0)),
					s.MarginStart(lerp(0, (rail-sq)/2)),
					s.PaddingY(6),
					s.PaddingStart(lerp(pad, (sq-glyph)/2)),
					s.PaddingEnd(lerp(pad, 0)),
				)
			}))
		}

		if it.Actions != nil {
			ui.Show(func() bool {
				return it.ShowAction || hover.Get() || cell.FocusWithin()
			}, func() {
				ui.Row().Style(
					s.Position(s.Absolute),
					s.InsetEnd(8),
					s.Top(0),
					s.Bottom(0),
					s.Gap(4),
					s.Align(s.Center),
				).Children(it.Actions)
			})
		}
	})
}
