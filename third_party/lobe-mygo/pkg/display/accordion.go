package display

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type AccordionVariant int

const (
	AccordionBorderless AccordionVariant = iota
	AccordionFilled
	AccordionOutlined
)

type AccordionIndicator int

const (
	AccordionIndicatorStart AccordionIndicator = iota
	AccordionIndicatorEnd
	AccordionIndicatorNone
)

type AccordionItem struct {
	// Key names the section in the open set and to the panel function.
	Key string
	// Title labels the section's header.
	Title string
	// Disabled keeps the section from opening or closing.
	Disabled bool
}

type AccordionProps struct {
	// Items are the sections, in order.
	Items []AccordionItem
	// Variant picks the look: Borderless shows the headers on hover only, Filled tints them,
	// Outlined draws a border around the sections and dividers between them.
	Variant AccordionVariant
	// Single keeps one section open: opening one closes the others.
	Single bool
	// Indicator places the arrow before the title, turning right to down, or after it, turning
	// down to up, or hides it.
	Indicator AccordionIndicator
	// Gap is the space between sections.
	Gap float32
}

var (
	accordionHover = ui.Animation{Duration: 150 * time.Millisecond, Ease: motion.EaseOut}
	accordionOpen  = ui.Animation{Duration: 200 * time.Millisecond, Ease: ui.EaseOut}
)

// Accordion shows sections that open and close below their headers; open holds the keys of the
// sections open and changes as they are clicked. panel builds the content of the section key.
func Accordion(open *ui.Set[string], p AccordionProps, panel func(key string)) ui.Element {
	acc := ui.AccordionBase()
	root := acc.Root
	root.Style(s.Width(s.Fill), s.Gap(p.Gap))
	if p.Variant == AccordionOutlined {
		root.Style(theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(s.BorderWidth(1), s.BorderColor(tk.BorderSecondary), s.Radius(tk.BorderRadiusLG), s.Overflow(s.Clip))
		}))
	}
	root.Children(func() {
		for i, it := range p.Items {
			accordionSection(acc, open, it, p, i, panel)
		}
	})
	return root
}

func accordionSection(acc *ui.AccordionParts, open *ui.Set[string], it AccordionItem, p AccordionProps, index int, panel func(string)) {
	// flag is the section's own open state, which its header toggles; the effect and the watch
	// keep it and the caller's set in step, so that programmatic changes to either show.
	flag := ui.NewSignal(open.PeekHas(it.Key)).OwnedWrite()
	ui.Effect(func() {
		in := open.Has(it.Key)
		if flag.Peek() != in {
			flag.Set(in)
		}
	})
	ui.Watch(flag.Get, func(in, _ bool) {
		// Programmatic writes to open already match in; do not re-apply
		// Single-mode pruning or overwrite caller-owned keys.
		if open.PeekHas(it.Key) == in {
			return
		}
		if !in {
			open.Delete(it.Key)
			return
		}
		if p.Single {
			for _, other := range p.Items {
				if other.Key != it.Key {
					open.Delete(other.Key)
				}
			}
		}
		open.Add(it.Key)
	})
	progress := ui.AnimateTo(func() float32 {
		if flag.Get() {
			return 1
		}
		return 0
	}, accordionOpen)

	ui.Column().Style(s.Width(s.Fill)).Children(func() {
		if p.Variant == AccordionOutlined && index > 0 {
			ui.Box().Style(
				s.Height(1),
				s.Width(s.Fill),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BorderSecondary) }),
			)
		}
		item := acc.Item(flag)
		trigger := item.Trigger
		trigger.Style(
			s.Width(s.Fill),
			s.Gap(8),
			s.Align(s.Center),
			s.FontSize(14),
			s.Cursor(s.CursorPointer),
			ui.Animate(&ui.Transition{Animation: accordionHover}),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				isOpen := flag.Get()
				attrs := []s.Attr{}
				switch p.Variant {
				case AccordionFilled:
					attrs = append(attrs, s.Padding(8, 16), s.Radius(tk.BorderRadius), s.Background(tk.FillTertiary))
					if !it.Disabled {
						attrs = append(attrs, s.Hover(s.Background(tk.FillSecondary)))
					}
				case AccordionOutlined:
					bottom := float32(12)
					if isOpen {
						bottom = 8
					}
					attrs = append(attrs, s.Padding(12, 16, bottom, 16))
					if !it.Disabled {
						attrs = append(attrs, s.Hover(s.Background(tk.FillTertiary)))
					}
				default:
					attrs = append(attrs, s.Padding(8, 8), s.Margin(0, -8), s.Radius(tk.BorderRadius))
					if !it.Disabled {
						attrs = append(attrs, s.Hover(s.Background(tk.FillTertiary)))
					}
				}
				if it.Disabled {
					attrs = append(attrs, s.TextColor(tk.TextDisabled))
				} else {
					attrs = append(attrs, s.TextColor(tk.Text))
				}
				return s.Of(attrs...)
			}),
		)
		if it.Disabled {
			trigger.Disabled(true)
			trigger.Style(s.Cursor(s.CursorNotAllowed))
		}
		trigger.Children(func() {
			if p.Indicator == AccordionIndicatorStart {
				ui.Icon(lucide.ChevronRight()).Style(
					s.FontSize(16),
					s.NoShrink(true),
					s.Rotate(func() float32 { return 90 * progress.Get() }),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
				)
			}
			ui.Text(it.Title).Style(s.Grow(1), s.MinWidth(0))
			if p.Indicator == AccordionIndicatorEnd {
				ui.Icon(lucide.ChevronDown()).Style(
					s.FontSize(16),
					s.NoShrink(true),
					s.Rotate(func() float32 { return 180 * progress.Get() }),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
				)
			}
		})

		item.Panel(func(content ui.Element) {
			indent := float32(0)
			if p.Indicator == AccordionIndicatorStart {
				indent = 24
			}
			content.Style(
				ui.Animate(&ui.Transition{Animation: accordionOpen}),
				s.Enter(s.Collapse(true), s.Opacity(0), s.Y(6)),
				s.Exit(s.Collapse(true), s.Opacity(0), s.Y(-6)),
				s.FontSize(14),
				s.LineHeight(1.6),
			)
			switch p.Variant {
			case AccordionOutlined:
				left := indent
				if left > 0 {
					left = 40
				} else {
					left = 16
				}
				content.Style(s.Padding(4, 16, 14, left))
			case AccordionFilled:
				content.Style(s.Padding(8, 16, 12, max(indent, 16)))
			default:
				content.Style(s.Padding(0, 0, 12, indent))
			}
			content.Children(func() { panel(it.Key) })
		})
	})
}
