package field

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/overlay"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type DatePickerProps struct {
	// Placeholder shows while no day is chosen: "Select date" when empty.
	Placeholder string
	// PlaceholderText supplies the placeholder in place of Placeholder, following what it reads.
	PlaceholderText func() string
	// Format writes the chosen day in the trigger, as time.Format takes it: "2006-01-02" when
	// empty.
	Format string
	// AllowClear adds a button that empties the value.
	AllowClear bool
	// DisabledDate reports the days that cannot be chosen, as the Calendar's.
	DisabledDate func(day time.Time) bool
	// WeekStart is the first day of each week: Sunday when zero.
	WeekStart time.Weekday
	// NoToday hides the calendar's Today button.
	NoToday bool
	// Variant picks the trigger's surface, as Input's.
	Variant InputVariant
	// Size sets the trigger's height (24, 32 or 40), padding and font size, as Input's.
	Size theme.Size
	// Disabled keeps the picker from opening.
	Disabled bool
	// DisabledWhen supplies the disabled state in place of Disabled, following what it reads.
	DisabledWhen func() bool
}

// DatePicker chooses a day into value, the zero time while none is chosen, from a Calendar that
// opens below its trigger and closes once a day is chosen. It returns the trigger.
func DatePicker(value *ui.Signal[time.Time], p DatePickerProps) ui.Element {
	format, placeholder := p.Format, p.Placeholder
	if format == "" {
		format = "2006-01-02"
	}
	disabled := boolOr(p.Disabled, p.DisabledWhen)
	open := ui.NewSignal(false)

	box := ui.Row()
	box.Style(s.Width(s.Fill), s.Align(s.Center))
	if p.Disabled || p.DisabledWhen != nil {
		box.Disabled(disabled)
	}

	c := ui.Current()
	placeholderText := func() string {
		if p.PlaceholderText != nil {
			return p.PlaceholderText()
		}
		if placeholder != "" {
			return placeholder
		}
		return l10n.TextOf(c, "datePickerPlaceholder")
	}
	clearable := func() bool { return p.AllowClear && !value.Get().IsZero() && !disabled() }

	var tr ui.Element
	box.Children(func() {
		tr = ui.ButtonBase()
		tr.FocusRing(false)
		styleFieldRow(tr, p.Size, p.Variant, func() bool { return false }, func() bool {
			return open.Get() || tr.Focused()
		})
		tr.Style(s.Cursor(s.CursorPointer))
		tr.Children(func() {
			ui.Text(func() string {
				if v := value.Get(); !v.IsZero() {
					return v.Format(format)
				}
				return placeholderText()
			}).Style(
				s.Grow(1),
				s.SingleLine(true),
				s.FontFeatures("tnum"),
				theme.Style(func(tk *theme.Tokens) s.Attr {
					if value.Get().IsZero() {
						return s.TextColor(tk.TextPlaceholder)
					}
					return s.TextColor(tk.Text)
				}),
			)
			ui.Icon(lucide.Calendar()).Style(
				s.NoShrink(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
				s.Dynamic(func() s.Attr {
					if clearable() {
						return s.Opacity(0)
					}
					return s.Attr{}
				}),
			)
		})
		if p.AllowClear {
			x := ui.ButtonBase()
			x.Label(l10n.Bind("clear"))
			x.Style(
				s.Position(s.Absolute),
				s.InsetEnd(10),
				s.Top(0),
				s.Height(s.Fill),
				s.Width(16),
				s.Radius(8),
				s.Align(s.Center),
				s.Justify(s.Center),
				s.Cursor(s.CursorPointer),
				optionTransition,
				theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.Of(
						s.TextColor(tk.TextTertiary),
						s.Hover(s.TextColor(tk.TextSecondary)),
					)
				}),
				s.Dynamic(func() s.Attr {
					if !clearable() {
						return s.Opacity(0)
					}
					return s.Attr{}
				}),
			)
			x.IgnoreInput(func() bool { return !clearable() })
			x.AccessHidden(func() bool { return !clearable() })
			x.OnClick(func() {
				if clearable() {
					value.Set(time.Time{})
				}
			})
			x.Children(func() { ui.Icon(lucide.CircleX()).Style(s.FontSize(14)) })
		}
	})

	overlay.Popover(tr, open, overlay.PopoverProps{Placement: overlay.Bottom}, func(panel ui.Element) {
		panel.Style(s.Padding(0), s.Radius(16))
		Calendar(value, CalendarProps{
			DisabledDate: p.DisabledDate,
			WeekStart:    p.WeekStart,
			NoToday:      p.NoToday,
		})
	})
	// A day chosen closes the calendar.
	ui.Watch(value.Get, func(_, _ time.Time) {
		if open.Peek() {
			open.Set(false)
		}
	})
	return tr
}
