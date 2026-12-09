package field

import (
	"math"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type SearchBarProps struct {
	// Placeholder shows while the query is empty: "Type keywords..." when empty.
	Placeholder string
	// PlaceholderText supplies the placeholder in place of Placeholder, following what it reads.
	PlaceholderText func() string
	// ShortKey, written as display.Hotkey takes it ("mod+k"), focuses the search from anywhere in
	// the window, and shows as a tag at the end while the search is empty and not focused.
	ShortKey string
	// Platform names the ShortKey's keys and picks what mod means, as display.HotkeyProps's.
	Platform display.HotkeyPlatform
	// Loading spins a loader in place of the search icon.
	Loading bool
	// Variant picks the surface, as Input's.
	Variant InputVariant
	// Size sets the height (24, 32 or 40), padding and font size, as Input's.
	Size theme.Size
	// OnSearch runs with the query when Enter is pressed.
	OnSearch func(query string)
}

// SearchBar is an Input for a search query: a search icon before it, a button clearing the query,
// and an optional window-wide shortcut that focuses it. It returns the text input.
func SearchBar(query *ui.Signal[string], p SearchBarProps) *ui.TextInputElement {
	var in *ui.TextInputElement
	root := fieldRow(p.Size)
	root.Style(s.Gap(4))
	root.Children(func() {
		var icon ui.Element
		if p.Loading {
			spin := ui.Loop(time.Second, ui.Linear)
			icon = ui.Icon(lucide.LoaderCircle())
			icon.Style(s.Rotate(func() float32 { return spin.Get() * 360 }))
		} else {
			icon = ui.Icon(lucide.Search())
		}
		icon.Style(
			s.MarginEnd(4),
			s.NoShrink(true),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextPlaceholder) }),
		)
		c := ui.Current()
		in = ui.TextInputBase(query)
		in.Search()
		in.Placeholder(func() string {
			if p.PlaceholderText != nil {
				return p.PlaceholderText()
			}
			if p.Placeholder != "" {
				return p.Placeholder
			}
			return l10n.TextOf(c, "searchPlaceholder")
		})
		in.FocusRing(false)
		in.OnKey(func(ev ui.KeyEvent) bool {
			if ev.Key == ui.KeyEscape && ev.Mods == 0 && !in.Composing() && query.Peek() != "" && in.Focused() && c.FocusTakesText() {
				in.ReplaceText(0, math.MaxInt, "")
				return true
			}
			return false
		})
		// Install a no-op OnSubmit when OnSearch is set so Enter is consumed by the input
		// (not leaked to enclosing Enter shortcuts), while invoking OnSearch via chained OnKey
		// so a caller's chained .OnSubmit(...) also runs.
		if p.OnSearch != nil {
			in.OnSubmit(func() {})
			in.OnKey(func(ev ui.KeyEvent) bool {
				if (ev.Mods == 0 || ev.Mods == ui.Shift) && !ev.Repeat && ev.Key == ui.KeyEnter {
					p.OnSearch(query.Peek())
				}
				return false
			})
		}
		in.Style(s.Grow(1), s.MinWidth(0), placeholderColor())
		root.Style(fieldSurface(p.Size, p.Variant, func() bool { return false }, in.Focused))
		ui.Show(func() bool { return query.Get() != "" }, func() {
			clear := ui.ButtonBase()
			clear.TabStop(false).KeepFocus()
			clear.Label(l10n.Bind("clear"))
			clear.Style(
				s.Width(16),
				s.Height(16),
				s.Radius(8),
				s.Align(s.Center),
				s.Justify(s.Center),
				s.NoShrink(true),
				s.Cursor(s.CursorPointer),
				optionTransition,
				theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.Of(
						s.TextColor(tk.TextTertiary),
						s.Hover(s.TextColor(tk.TextSecondary)),
					)
				}),
			)
			clear.OnClick(func() {
				if !in.FocusWithin() {
					in.Focus()
				}
				if !in.Focused() || !c.FocusTakesText() {
					return
				}
				in.ReplaceText(0, math.MaxInt, "")
			})
			clear.Children(func() { ui.Icon(lucide.CircleX()).Style(s.FontSize(14)) })
		}, func() {
			if p.ShortKey == "" {
				return
			}
			ui.Show(func() bool { return !in.Focused() }, func() {
				display.Hotkey(p.ShortKey, display.HotkeyProps{
					Compact:  true,
					Size:     p.Size,
					Platform: p.Platform,
				}).Style(theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
			})
		})
	})
	root.OnPointer(func(ev ui.PointerEvent) {
		if ev.Kind == ui.PointerPress && ev.Button == 0 && !in.FocusWithin() {
			in.Focus()
		}
	})
	if p.ShortKey != "" {
		if mods, key, ok := display.HotkeyBinding(p.ShortKey, p.Platform); ok {
			if searchBarShortcutYieldsToText(mods, key) {
				// A key that types, as "/" or Space, types where a field
				// takes text. A window Shortcut takes a key it matches even
				// when its function declines it, so while a field takes text
				// the shortcut must not be registered for a key the field
				// would type: in a non-modal overlay's panel no binding tells
				// of a focus moving into the panel. A shortcut can only take a
				// key, so the guard is applied as each key comes, and reading
				// the keys held has it applied again then, before the key is
				// routed.
				c := ui.Current()
				ui.Show(func() bool {
					c.KeysDown()
					return !c.FocusTakesText()
				}, func() {
					ui.Shortcut(mods, key, func() { in.Focus() })
				})
			} else {
				// A key that types nothing, as F2 or Enter, keeps the
				// shortcut while a field takes text. Registered as a window
				// Shortcut, never on the root's OnKey: a focused button takes
				// Space and Enter before the window's shortcuts, and the
				// search must stay behind that activation.
				ui.Shortcut(mods, key, func() { in.Focus() })
			}
		}
	}
	return in
}

// searchBarShortcutYieldsToText reports whether a focused field takes the
// shortcut's key as text, so that the shortcut leaves it: a key that types a
// character with Shift at most, as "/" types a slash. A function key as F2
// types nothing, and neither does Escape, so they keep the shortcut even
// while a field has the focus.
func searchBarShortcutYieldsToText(mods ui.Modifiers, key ui.Key) bool {
	if mods&^ui.Shift != 0 {
		return false
	}
	switch key {
	case ui.KeySpace, ui.KeyMinus, ui.KeyEqual, ui.KeyComma, ui.KeyPeriod, ui.KeySlash,
		ui.KeySemicolon, ui.KeyQuote, ui.KeyBracketLeft, ui.KeyBracketRight,
		ui.KeyBackslash, ui.KeyBackquote:
		return true
	}
	return key >= ui.Key0 && key <= ui.Key9 || key >= ui.KeyA && key <= ui.KeyZ
}
