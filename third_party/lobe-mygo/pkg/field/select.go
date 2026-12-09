package field

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type SelectOption struct {
	// Value is what choosing the option puts in the selection.
	Value string
	// Label is the option's text, in the popup and in the trigger once chosen.
	Label string
	// Icon shows before the label.
	Icon *ui.SVG
	// Disabled dims the option and keeps it from being chosen.
	Disabled bool
}

type SelectProps struct {
	// Options are the choices, in order.
	Options []SelectOption
	// OptionsSource supplies the choices in place of Options, following what it reads.
	OptionsSource func() []SelectOption
	// Placeholder shows in the trigger while nothing is chosen.
	Placeholder string
	// PlaceholderText supplies the placeholder in place of Placeholder, following what it reads.
	PlaceholderText func() string
	// Variant picks the trigger's surface, as Input's.
	Variant InputVariant
	// Size sets the trigger height (24, 32 or 40), padding and font size.
	Size theme.Size
	// Disabled keeps the select from opening.
	Disabled bool
	// DisabledWhen supplies the disabled state in place of Disabled, following what it reads.
	DisabledWhen func() bool
	// OnChange runs with the value chosen after the user chooses it, and not for the app's own
	// updates of the selection.
	OnChange func(value string)
}

var (
	optionTransition = ui.Animate(&ui.Transition{
		Animation: ui.Animation{Duration: 150 * time.Millisecond, Ease: motion.EaseOut},
		Colors:    true,
	})
	arrowTurn = ui.Animation{Duration: 150 * time.Millisecond, Ease: motion.EaseOut}
)

// Select chooses one of its options into selected from a popup below its trigger. The arrows open
// it and move among the options, Enter or Space chooses one and Escape closes it, as a click does.
// It returns the trigger.
func Select(selected *ui.Signal[string], p SelectProps) ui.Element {
	minHeight, fontSize, padX, padY := float32(32), float32(14), float32(11), float32(4)
	switch p.Size {
	case theme.Small:
		minHeight, fontSize, padX, padY = 24, 12, 8, 0
	case theme.Large:
		minHeight, fontSize, padX, padY = 40, 16, 12, 6
	}
	disabled := boolOr(p.Disabled, p.DisabledWhen)
	options := func() []SelectOption {
		if p.OptionsSource != nil {
			return p.OptionsSource()
		}
		return p.Options
	}

	sel := ui.SelectBase(selected)
	tr := sel.Trigger
	if p.Disabled || p.DisabledWhen != nil {
		tr.Disabled(disabled)
	}
	tr.Style(
		s.MinHeight(minHeight),
		s.Padding(padY, padX),
		s.Gap(8),
		s.Align(s.Center),
		s.FontSize(fontSize),
		fieldTransition,
		fieldSurface(p.Size, p.Variant, func() bool { return false }, sel.Open),
		s.Dynamic(func() s.Attr {
			if disabled() {
				return s.Cursor(s.CursorNotAllowed)
			}
			return s.Cursor(s.CursorPointer)
		}),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			if disabled() {
				return s.TextColor(tk.TextDisabled)
			}
			return s.Attr{}
		}),
	)
	tr.Unselectable()
	if p.OnChange != nil {
		tr.OnChange(func() { p.OnChange(selected.Peek()) })
	}

	tr.Children(func() {
		ui.Row().Style(s.Grow(1), s.MinWidth(0), s.Gap(8), s.Align(s.Center)).Children(func() {
			ui.Dynamic(func() {
				v := selected.Get()
				list := options()
				var current *SelectOption
				for i := range list {
					if list[i].Value == v {
						current = &list[i]
					}
				}
				switch {
				case current != nil:
					if current.Icon != nil {
						ui.Icon(current.Icon).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.TextColor(tk.TextSecondary)
						}))
					}
					ui.Text(current.Label).Style(s.SingleLine(true), s.MinWidth(0)).TooltipTruncated()
				default:
					ui.Text(func() string {
						if p.PlaceholderText != nil {
							return p.PlaceholderText()
						}
						return p.Placeholder
					}).Style(
						s.SingleLine(true),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextPlaceholder) }),
					)
				}
			})
		})
		turn := ui.AnimateTo(func() float32 {
			if sel.Open() {
				return 180
			}
			return 0
		}, arrowTurn)
		ui.Icon(lucide.ChevronDown()).Style(
			s.FontSize(16),
			s.NoShrink(true),
			s.Rotate(func() float32 { return turn.Get() }),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
		)
	})

	sel.Popup(func(panel ui.Element) {
		c := ui.Current()
		panel.Style(
			s.Padding(4),
			s.MaxHeight(256),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgElevated) }),
			motion.Popup().Attr(),
		)
		theme.Elevate(panel, theme.BoxShadowSecondary)
		panel.Children(func() {
			if p.OptionsSource != nil {
				var focusedVal string
				var hasFocused bool
				ui.Dynamic(func() {
					opts := p.OptionsSource()
					restore := focusedVal
					hadFocus := hasFocused
					var restoreEl ui.Element
					for _, o := range opts {
						val := o.Value
						item := selectOption(sel, selected, o)
						// Observe focus via Watch rather than OnFocus so SelectParts.Item's own
						// OnFocus (which updates accessibility selection) is preserved.
						ui.Watch(item.Focused, func(in, _ bool) {
							if in {
								focusedVal = val
								hasFocused = true
							}
						})
						if hadFocus && val == restore && !o.Disabled {
							restoreEl = item
						}
					}
					if hadFocus {
						c.Post(func() {
							if !sel.Open() {
								return
							}
							if restoreEl.Valid() {
								restoreEl.Focus()
							} else {
								hasFocused = false
								focusedVal = ""
								panel.Focus()
							}
						})
					}
				})
				return
			}
			for _, o := range p.Options {
				selectOption(sel, selected, o)
			}
		})
	}, ui.Placement{Side: ui.SideBottom, Align: s.Start, Offset: 4, MatchWidth: true})
	return tr
}

func selectOption(sel *ui.SelectParts[string], selected *ui.Signal[string], o SelectOption) ui.Element {
	item := sel.Item(o.Value)
	item.Disabled(o.Disabled)
	item.Style(
		s.Padding(6, 12),
		s.MinHeight(32),
		s.Gap(8),
		s.Align(s.Center),
		s.AlignSelf(s.Stretch),
		s.FontSize(14),
		s.Cursor(s.CursorPointer),
		optionTransition,
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(
				s.Radius(tk.BorderRadiusSM),
				s.TextColor(tk.Text),
				s.Hover(s.Background(tk.FillTertiary)),
				s.Focused(s.Background(tk.FillTertiary)),
				s.Disabled(s.TextColor(tk.TextDisabled), s.Cursor(s.CursorNotAllowed)),
			)
		}),
	)
	item.Children(func() {
		if o.Icon != nil {
			ui.Icon(o.Icon).Style(s.FontSize(14), theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.TextColor(tk.TextSecondary)
			}))
		}
		ui.Text(o.Label).Style(s.Grow(1), s.MinWidth(0), s.SingleLine(true))
		ui.Icon(lucide.Check()).Style(
			s.FontSize(14),
			s.Margin(0, 0, 0, 8),
			s.Dynamic(func() s.Attr {
				if selected.Get() == o.Value {
					return s.Attr{}
				}
				return s.Opacity(0)
			}),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Primary) }),
		)
	})
	return item
}
