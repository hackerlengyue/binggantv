package field

import (
	"math"
	"strconv"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type InputNumberProps struct {
	// Min and Max bound the value; equal, as both zero, they leave it unbounded.
	Min, Max float64
	// Step is how far the arrows, Up and Down move the value: 1 when zero.
	Step float64
	// Precision fixes the digits shown after the point; 0 shows as many as the value has.
	Precision int
	// NoControls hides the up and down arrows at the end.
	NoControls bool
	// Placeholder shows while the field is empty.
	Placeholder string
	// PlaceholderText supplies the placeholder in place of Placeholder, following what it reads.
	PlaceholderText func() string
	// Variant picks the surface, as Input's.
	Variant InputVariant
	// Size sets the height (24, 32 or 40), padding and font size, as Input's.
	Size theme.Size
	// ReadOnly keeps the value from being edited while true; the text can still be selected and copied.
	ReadOnly bool
	// ReadOnlyWhen supplies the read-only state in place of ReadOnly, following what it reads.
	ReadOnlyWhen func() bool
	// Disabled keeps the field from taking focus or editing its value while true.
	// Prefer Disabled / DisabledWhen over calling Element.Disabled on the returned
	// element so the whole field row (including steppers) disables together and a
	// dynamic disable suppresses blur-commit synchronously.
	Disabled bool
	// DisabledWhen supplies the disabled state in place of Disabled, following what it reads.
	DisabledWhen func() bool
	// OnChange runs with the committed value after the user edits it: a typed text submitted or
	// left, an arrow pressed. It does not run for the app's own updates of the value.
	OnChange func(float64)
}

// InputNumber edits value as a number: typed text takes effect on Enter, Cmd/Ctrl+Enter or when
// the field loses the focus, clamped to the bounds, and the arrows at the end, Up and Down step
// it. It returns the text input.
func InputNumber(value *ui.Signal[float64], p InputNumberProps) ui.Element {
	step := p.Step
	if step <= 0 {
		step = 1
	}
	readOnly := boolOr(p.ReadOnly, p.ReadOnlyWhen)
	disabledProp := boolOr(p.Disabled, p.DisabledWhen)
	controlsDisabled := func() bool { return readOnly() || disabledProp() }
	format := func(v float64) string {
		if p.Precision > 0 {
			return strconv.FormatFloat(v, 'f', p.Precision, 64)
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	clamp := func(v float64) float64 {
		if p.Min != p.Max {
			v = math.Min(math.Max(v, p.Min), p.Max)
		}
		if p.Precision > 0 {
			k := math.Pow(10, float64(p.Precision))
			v = math.Round(v*k) / k
		}
		return v
	}
	c := ui.Current()
	draft := ui.NewSignal(format(value.Peek()))
	dirty := false

	parseDraft := func(fallback float64) float64 {
		if f, err := strconv.ParseFloat(strings.TrimSpace(draft.Peek()), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return clamp(f)
		}
		return fallback
	}
	commit := func() {
		if readOnly() || disabledProp() {
			return
		}
		if !dirty {
			draft.Set(format(value.Peek()))
			return
		}
		dirty = false
		prev := value.Peek()
		next := parseDraft(prev)
		value.Set(next)
		draft.Set(format(next))
		if next != prev && p.OnChange != nil {
			p.OnChange(next)
		}
	}
	stepBy := func(delta float64) {
		if readOnly() || disabledProp() {
			return
		}
		prev := value.Peek()
		base := prev
		if dirty {
			base = parseDraft(prev)
			dirty = false
		}
		next := clamp(base + delta)
		value.Set(next)
		draft.Set(format(next))
		if next != prev && p.OnChange != nil {
			p.OnChange(next)
		}
	}

	var in *ui.TextInputElement
	stepFromControl := func(delta float64) {
		if disabledProp() || readOnly() {
			return
		}
		if !in.Focused() {
			in.Focus()
		}
		if !in.Focused() || !c.FocusTakesText() || readOnly() || disabledProp() {
			return
		}
		stepBy(delta)
	}
	root := fieldRow(p.Size)
	if p.Disabled || p.DisabledWhen != nil {
		root.Disabled(disabledProp)
	}
	root.Children(func() {
		in = ui.TextInputBase(draft)
		in.Placeholder(placeholderText(p.Placeholder, p.PlaceholderText))
		in.ReadOnly(readOnly)
		in.FocusRing(false)
		in.OnChange(func() { dirty = true })
		in.OnSubmit(commit)
		in.OnKey(func(ev ui.KeyEvent) bool {
			if in.Composing() {
				// Prevent Cmd/Ctrl+Enter from leaking to an enclosing submit shortcut
				// (which could move focus and blur-commit a half-composed draft).
				if ev.Key == ui.KeyEnter && ev.Mods == ui.Cmd {
					return true
				}
				return false
			}
			if !in.Focused() || !c.FocusTakesText() || readOnly() || disabledProp() {
				return false
			}
			switch {
			case ev.Key == ui.KeyEnter && ev.Mods == ui.Cmd && !ev.Repeat:
				// Commit pending numeric edits before an enclosing Cmd/Ctrl+Enter
				// shortcut (such as modal submission) reads value, then let the
				// shortcut run.
				commit()
				return false
			case ev.Mods == 0 && ev.Key == ui.KeyUp:
				stepBy(step)
				return true
			case ev.Mods == 0 && ev.Key == ui.KeyDown:
				stepBy(-step)
				return true
			}
			return false
		})
		in.OnFocus(func(has bool) {
			if !has {
				commit()
			}
		})
		in.Style(s.Grow(1), s.MinWidth(0), s.FontFeatures("tnum"), placeholderColor())
		root.Style(fieldSurface(p.Size, p.Variant, func() bool { return false }, in.Focused))
		if p.NoControls {
			return
		}
		ui.Column().Style(s.NoShrink(true), s.MarginEnd(-6)).Children(func() {
			numberControl(p.Size, lucide.ChevronUp(), "numberIncrease", controlsDisabled, func() { stepFromControl(step) })
			numberControl(p.Size, lucide.ChevronDown(), "numberDecrease", controlsDisabled, func() { stepFromControl(-step) })
		})
	})
	root.OnPointer(func(ev ui.PointerEvent) {
		if ev.Kind == ui.PointerPress && ev.Button == 0 && !in.FocusWithin() {
			in.Focus()
		}
	})
	// Follow programmatic updates whenever the user does not have an uncommitted draft edit.
	ui.Watch(value.Get, func(v, _ float64) {
		if !dirty {
			draft.Set(format(v))
		}
	})
	return in.Element
}

func numberControl(size theme.Size, glyph *ui.SVG, labelKey string, disabled func() bool, step func()) {
	w, h, icon, radius := float32(20), float32(13), float32(12), float32(4)
	switch size {
	case theme.Small:
		w, h, icon, radius = 16, 10, 10, 3
	case theme.Large:
		w, h, icon = 22, 15, 13
	}
	b := ui.ButtonBase()
	b.KeepFocus()
	b.Disabled(disabled)
	b.Label(l10n.Bind(labelKey))
	b.Style(
		s.Width(w),
		s.Height(h),
		s.Radius(radius),
		s.Align(s.Center),
		s.Justify(s.Center),
		s.Cursor(s.CursorPointer),
		s.Disabled(s.Cursor(s.CursorDefault)),
		optionTransition,
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(
				s.TextColor(tk.TextTertiary),
				s.Hover(s.Background(tk.FillSecondary), s.TextColor(tk.Text)),
			)
		}),
	)
	b.OnClick(step)
	b.Children(func() { ui.Icon(glyph).Style(s.FontSize(icon)) })
}

// InputPassword is an Input that hides what it holds, with an eye button at the end that shows
// it. It returns the text input.
func InputPassword(value *ui.Signal[string], p InputProps) *ui.TextInputElement {
	invalid := boolOr(p.Invalid, p.InvalidWhen)
	visible := ui.NewSignal(false)
	var in *ui.TextInputElement
	root := fieldRow(p.Size)
	root.Children(func() {
		affix(p.Prefix)
		in = ui.TextInputBase(value)
		in.Placeholder(placeholderText(p.Placeholder, p.PlaceholderText))
		in.Password(func() bool { return !visible.Get() })
		in.Invalid(invalid)
		in.FocusRing(false)
		in.Style(s.Grow(1), s.MinWidth(0), placeholderColor())
		root.Style(fieldSurface(p.Size, p.Variant, invalid, in.Focused))
		c := ui.Current()
		b := ui.ButtonBase()
		b.Label(func() string {
			if visible.Get() {
				return l10n.TextOf(c, "hidePassword")
			}
			return l10n.TextOf(c, "showPassword")
		})
		b.Style(
			s.Align(s.Center),
			s.Justify(s.Center),
			s.NoShrink(true),
			s.Cursor(s.CursorPointer),
			optionTransition,
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(
					s.TextColor(tk.TextTertiary),
					s.Hover(s.TextColor(tk.Text)),
				)
			}),
		)
		b.OnClick(func() { visible.Set(!visible.Peek()) })
		b.Children(func() {
			ui.Icon(func() *ui.SVG {
				if visible.Get() {
					return lucide.Eye()
				}
				return lucide.EyeOff()
			}).Style(s.FontSize(16))
		})
	})
	return in
}
