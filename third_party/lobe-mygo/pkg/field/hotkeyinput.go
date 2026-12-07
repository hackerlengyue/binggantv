package field

import (
	"slices"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type HotkeyInputProps struct {
	// Placeholder shows while no shortcut is set: "Press keys to record shortcut" when empty.
	Placeholder string
	// PlaceholderText supplies the placeholder in place of Placeholder, following what it reads.
	PlaceholderText func() string
	// ResetValue is the default shortcut; a reset button brings it back while the value differs.
	ResetValue string
	// AllowClear adds a button that removes the shortcut.
	AllowClear bool
	// Conflicts are shortcuts taken elsewhere, which recording refuses.
	Conflicts []string
	// OnConflict runs with a refused shortcut.
	OnConflict func(keys string)
	// Platform names the keys and picks what mod means, as display.HotkeyProps's.
	Platform display.HotkeyPlatform
	// Variant picks the surface, as Input's.
	Variant InputVariant
	// Disabled keeps the shortcut from changing.
	Disabled bool
	// DisabledWhen supplies the disabled state in place of Disabled, following what it reads.
	DisabledWhen func() bool
}

type hotkeyRecord struct {
	invalid, conflict bool
}

// HotkeyInput records a keyboard shortcut into value, written as display.Hotkey takes it: focus
// it and press the keys. A shortcut needs a modifier and one other key, and may not be one of
// p.Conflicts. It returns the focusable control.
func HotkeyInput(value *ui.Signal[string], p HotkeyInputProps) ui.Element {
	disabled := boolOr(p.Disabled, p.DisabledWhen)
	rec := ui.NewSignal(hotkeyRecord{})
	var control ui.Element

	invalid := func() bool {
		r := rec.Get()
		return r.invalid || r.conflict
	}

	col := ui.Column()
	col.Style(s.Gap(8), s.Width(s.Fill))
	col.Children(func() {
		box := ui.Row()
		box.Style(
			s.MinHeight(32),
			s.PaddingX(12),
			s.Gap(8),
			s.Align(s.Center),
			s.FontSize(14),
			fieldTransition,
			s.Dynamic(func() s.Attr {
				if disabled() {
					return s.Of(s.Cursor(s.CursorNotAllowed), s.Opacity(0.5))
				}
				return s.Cursor(s.CursorText)
			}),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(
					s.TextColor(tk.Text),
					s.FocusWithin(s.Background(tk.FillSecondary)),
				)
			}),
		)
		box.Children(func() {
			control = ui.ButtonBase()
			control.Role(ui.RoleTextField)
			control.FocusRing(false)
			control.Style(
				s.Grow(1),
				s.MinWidth(0),
				s.AlignSelf(s.Stretch),
				s.Align(s.Center),
				s.Justify(s.Start),
				s.Cursor(s.CursorText),
			)
			box.Style(fieldSurface(theme.Middle, p.Variant, invalid, control.Focused))
			if p.Disabled || p.DisabledWhen != nil {
				control.Disabled(disabled)
			}
			control.OnKey(func(ev ui.KeyEvent) bool {
				if disabled() {
					return false
				}
				if ev.Key == ui.KeyTab && ev.Mods&^ui.Shift == 0 {
					return false
				}
				keys, ok := display.FormatHotkey(ev.Mods, ev.Key, p.Platform)
				if !ok {
					return true
				}
				mods, _, _ := display.HotkeyBinding(keys, p.Platform)
				next := hotkeyRecord{invalid: mods == 0}
				switch {
				case next.invalid:
				case slices.Contains(p.Conflicts, keys) && keys != p.ResetValue:
					next.conflict = true
					if p.OnConflict != nil {
						p.OnConflict(keys)
					}
				default:
					value.Set(keys)
				}
				rec.Set(next)
				return true
			})
			control.Children(func() {
				ui.Show(func() bool { return value.Get() == "" }, func() {
					ui.Text(func() string {
						if p.PlaceholderText != nil {
							return p.PlaceholderText()
						}
						if p.Placeholder != "" {
							return p.Placeholder
						}
						return l10n.Text("hotkeyPlaceholder")
					}).Style(
						s.SingleLine(true),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
					)
				}, func() {
					display.Hotkey(value, display.HotkeyProps{Platform: p.Platform})
				})
			})
			ui.Show(func() bool {
				return !control.Focused() && value.Get() != "" && !disabled()
			}, func() {
				ui.Row().Style(s.Gap(4), s.Margin(0, -6, 0, 0)).Children(func() {
					ui.Show(func() bool {
						return p.ResetValue != "" && value.Get() != p.ResetValue
					}, func() {
						action.ActionIcon(lucide.Undo2(), action.ActionIconProps{
							Size:      theme.Small,
							Variant:   action.ActionIconFilled,
							TitleText: func() string { return l10n.Text("hotkeyReset") },
						}).OnClick(func() {
							value.Set(p.ResetValue)
							rec.Set(hotkeyRecord{})
						})
					})
					if p.AllowClear {
						action.ActionIcon(lucide.X(), action.ActionIconProps{
							Size:      theme.Small,
							Variant:   action.ActionIconFilled,
							TitleText: func() string { return l10n.Text("hotkeyClear") },
						}).OnClick(func() {
							value.Set("")
							rec.Set(hotkeyRecord{})
						})
					}
				})
			})
		})
		ui.Show(func() bool { return rec.Get().conflict }, func() {
			ui.Text(func() string { return l10n.Text("hotkeyConflict") }).Style(
				s.FontSize(12),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Error) }),
			)
		})
		ui.Show(func() bool {
			r := rec.Get()
			return r.invalid && !r.conflict
		}, func() {
			ui.Text(func() string { return l10n.Text("hotkeyInvalid") }).Style(
				s.FontSize(12),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Error) }),
			)
		})
	})
	return control
}
