package choice

import (
	"slices"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type ToggleGroupVariant int

const (
	ToggleOutlined ToggleGroupVariant = iota
	ToggleBorderless
	ToggleSegmented
)

type ToggleItem struct {
	// Value is what the item puts in the selection.
	Value string
	// Label is the item's text, and its name to assistive technology.
	Label string
	// LabelText, when not nil, supplies the text in place of Label, following what it reads.
	LabelText func() string
	// Icon shows before the label; an item may have either or both.
	Icon *ui.SVG
	// Disabled keeps the item from toggling.
	Disabled bool
}

type ToggleGroupProps struct {
	// Items are the toggles, in order.
	Items []ToggleItem
	// Variant picks the look: Outlined joins the items in a border with dividers, Borderless
	// spaces them apart, Segmented puts them on a track as Segmented does.
	Variant ToggleGroupVariant
	// Size sets the item height: 24 or 28 (26 or 32 Segmented).
	Size theme.Size
	// Multiple lets any number of items be pressed; one or none is otherwise.
	Multiple bool
}

var toggleFade = ui.Animate(&ui.Transition{
	Animation: ui.Animation{Duration: 120 * time.Millisecond, Ease: motion.EaseOut},
	Colors:    true,
})

// ToggleGroup shows toggle buttons whose pressed values *selected holds, in the order of the items.
func ToggleGroup(selected *ui.Signal[[]string], p ToggleGroupProps) ui.Element {
	items := p.Items
	root := ui.Row().Style(s.Align(s.Center), s.AlignSelf(s.Start), s.NoShrink(true))
	switch p.Variant {
	case ToggleOutlined:
		root.Style(
			s.BorderWidth(1),
			s.Overflow(s.Clip),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.Radius(tk.BorderRadius), s.BorderColor(tk.BorderSecondary))
			}),
		)
	case ToggleBorderless:
		root.Style(s.Gap(2))
	case ToggleSegmented:
		root.Style(
			s.Padding(3),
			s.Gap(4),
			s.BorderWidth(1),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(
					s.Radius(tk.BorderRadiusLG),
					s.BorderColor(tk.FillQuaternary),
					s.Background(tk.BgLayout),
				)
			}),
		)
	}

	ons := make([]*ui.Signal[bool], len(items))
	for i, it := range items {
		it := it
		on := ui.NewSignal(slices.Contains(selected.Peek(), it.Value))
		ons[i] = on
		ui.Watch(func() bool { return slices.Contains(selected.Get(), it.Value) }, func(v, _ bool) {
			on.Set(v)
		})
	}

	root.Children(func() {
		for i, it := range items {
			if p.Variant == ToggleOutlined && i > 0 {
				ui.Box().Style(
					s.Width(1),
					s.AlignSelf(s.Stretch),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BorderSecondary) }),
				)
			}
			toggleItem(selected, ons, i, it, p)
		}
	})
	return root
}

func toggleItem(selected *ui.Signal[[]string], ons []*ui.Signal[bool], i int, it ToggleItem, p ToggleGroupProps) {
	on := ons[i]
	read := func() string {
		if it.LabelText != nil {
			return it.LabelText()
		}
		return it.Label
	}

	b := ui.ToggleBase(on)
	b.Key(i)
	b.Label(read)
	b.Style(
		s.Gap(4),
		s.Align(s.Center),
		s.Justify(s.Center),
		s.NoShrink(true),
		s.Cursor(s.CursorPointer),
		toggleFade,
	).Unselectable().Group()
	if it.Disabled {
		b.Disabled(true).Style(s.Cursor(s.CursorNotAllowed))
	}

	b.OnChange(func() {
		turnedOn := on.Peek()
		next := []string{}
		for j, other := range p.Items {
			checked := ons[j].Peek()
			switch {
			case j == i:
				checked = turnedOn
			case !p.Multiple && turnedOn:
				checked = false
			}
			if checked {
				next = append(next, other.Value)
			}
		}
		selected.Set(next)
	})

	if p.Variant == ToggleSegmented {
		height, padding, font := float32(32), float32(12), float32(13)
		if p.Size == theme.Small {
			height, padding, font = 26, 10, 12
		}
		b.Style(
			s.Height(height),
			s.PaddingX(padding),
			s.FontSize(font),
			s.FontWeight(500),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				attrs := []s.Attr{s.Radius(tk.BorderRadius)}
				switch {
				case it.Disabled:
					attrs = append(attrs, s.TextColor(tk.TextDisabled))
				case on.Get():
					attrs = append(attrs,
						s.Background(tk.BgElevated),
						s.TextColor(tk.Text),
						theme.ElevateAttr(theme.BoxShadowTertiary),
						s.GroupHover(s.TextColor(tk.Text)),
					)
				default:
					attrs = append(attrs,
						s.TextColor(tk.TextSecondary),
						s.GroupHover(s.TextColor(tk.Text)),
					)
				}
				return s.Of(attrs...)
			}),
		)
	} else {
		height, padding := float32(28), float32(8)
		if p.Size == theme.Small {
			height, padding = 24, 6
		}
		b.Style(s.Height(height), s.PaddingX(padding), s.FontSize(12))
		if p.Variant == ToggleBorderless {
			b.Style(theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadius) }))
		}
		b.Style(theme.Style(func(tk *theme.Tokens) s.Attr {
			switch {
			case it.Disabled && on.Get():
				return s.Of(s.Background(tk.FillSecondary), s.TextColor(tk.TextDisabled))
			case it.Disabled:
				return s.TextColor(tk.TextDisabled)
			case on.Get():
				return s.Of(
					s.Background(tk.FillSecondary),
					s.TextColor(tk.Text),
					s.GroupHover(s.Background(tk.Fill), s.TextColor(tk.TextSecondary)),
				)
			default:
				return s.Of(
					s.TextColor(tk.TextTertiary),
					s.GroupHover(s.Background(tk.FillSecondary), s.TextColor(tk.TextSecondary)),
				)
			}
		}))
	}

	b.Children(func() {
		if it.Icon != nil {
			ui.Icon(it.Icon).Style(s.FontSize(16))
		}
		ui.Show(func() bool { return read() != "" }, func() {
			ui.Text(read).Style(s.SingleLine(true))
		})
	})
}
