package overlay

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type MenuItem struct {
	// Key is what DropdownMenuProps.OnChoose gets when the item is chosen.
	Key string
	// Label is the item's text.
	Label string
	// Icon shows before the label.
	Icon *ui.SVG
	// Hotkey shows a key combination in a key cap at the end of the row, written as display.Hotkey
	// takes it, as "mod+d"; it does not bind the keys.
	Hotkey string
	// Extra shows text at the end of the row, after the label.
	Extra string
	// Danger colors the item with the error color.
	Danger bool
	// Disabled dims the item and keeps it from being chosen.
	Disabled bool
	// Divider makes the item a line between groups; its other fields are ignored.
	Divider bool
}

type DropdownMenuProps struct {
	// Items are the menu's rows, in order.
	Items []MenuItem
	// ItemsSource, when not nil, supplies the menu's rows in place of Items, read as the menu
	// opens and whenever what it reads changes.
	ItemsSource func() []MenuItem
	// OnChoose runs with the Key of the item chosen, after the menu closed.
	OnChoose func(key string)
}

// menuItemTransition animates the colors of a row as the pointer moves over it.
var menuItemTransition = ui.Animate(&ui.Transition{
	Animation: ui.Animation{Duration: 150 * time.Millisecond, Ease: motion.EaseOut},
	Colors:    true,
})

// DropdownMenu shows a menu of its rows below a trigger while open is true. trigger gives the
// trigger, a button without a look, its look and content, as action.StyleButton does. Pressing the
// trigger, or Enter, Space or Down on it, opens the menu; it returns the trigger. Choosing an item
// closes the menu and runs p.OnChoose with its Key; Escape and a press outside close it without
// choosing, and a disabled item or a divider cannot be chosen.
func DropdownMenu(open *ui.Signal[bool], p DropdownMenuProps, trigger func(ui.Element)) ui.Element {
	if open == nil {
		return ui.Element{}
	}
	m := ui.MenuBase(open)
	if trigger != nil {
		trigger(m.Trigger)
	}
	m.Popup(func(panel ui.Element) {
		menuPanel(panel)
		menuRows(m, p)
	}, ui.Placement{Side: ui.SideBottom, Align: s.Start, Offset: 6})
	return m.Trigger
}

// ContextMenu gives target a menu of its rows that opens where target is clicked with the secondary
// button, or Control-clicked on macOS, and below it on the menu key or Shift+F10 while it has the
// focus. Choosing an item closes the menu and runs p.OnChoose with its Key.
func ContextMenu(target ui.Element, p DropdownMenuProps) {
	if target.ID() == 0 {
		return
	}
	m := ui.ContextMenuBase(target, ui.NewSignal(false))
	m.Popup(func(panel ui.Element) {
		menuPanel(panel)
		menuRows(m, p)
	})
}

// menuPanel styles a menu's panel: an elevated surface with the shadow of a popover.
func menuPanel(panel ui.Element) {
	panel.Style(
		s.Padding(4),
		s.MinWidth(220),
		motion.Popup().Attr(),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(s.Radius(tk.BorderRadius), s.Background(tk.BgElevated))
		}),
	)
	theme.Elevate(panel, theme.BoxShadowSecondary)
}

type menuRowKey struct {
	divider bool
	key     string
	occ     int
	idx     int
}

type menuEntry struct {
	rowKey menuRowKey
	item   MenuItem
}

func buildMenuEntries(items []MenuItem) []menuEntry {
	entries := make([]menuEntry, len(items))
	counts := make(map[string]int, len(items))
	for i, it := range items {
		var rk menuRowKey
		switch {
		case it.Divider:
			rk = menuRowKey{divider: true, idx: i}
		case it.Key != "":
			occ := counts[it.Key]
			counts[it.Key] = occ + 1
			rk = menuRowKey{key: it.Key, occ: occ}
		default:
			rk = menuRowKey{idx: i}
		}
		entries[i] = menuEntry{rowKey: rk, item: it}
	}
	return entries
}

// menuRows makes the menu's rows, preserving row identity and keyboard focus across ItemsSource
// updates when item keys stay the same.
func menuRows(m *ui.MenuParts, p DropdownMenuProps) {
	renderRow := func(entry *ui.Store[menuEntry]) {
		if entry.Peek().item.Divider {
			m.Separator().Style(
				s.Height(1),
				s.Margin(4, 0),
				s.AlignSelf(s.Stretch),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.Border) }),
			)
			return
		}
		menuItem(m, entry, p.OnChoose)
	}
	keyFn := func(e menuEntry) menuRowKey { return e.rowKey }
	if p.ItemsSource != nil {
		ui.ForStore(func() []menuEntry { return buildMenuEntries(p.ItemsSource()) }, keyFn, renderRow)
		return
	}
	ui.ForStore(buildMenuEntries(p.Items), keyFn, renderRow)
}

func menuItem(m *ui.MenuParts, entry *ui.Store[menuEntry], choose func(string)) ui.Element {
	disabled := entry.Select(func(e *menuEntry) bool { return e.item.Disabled })
	label := entry.Select(func(e *menuEntry) string { return e.item.Label })
	extra := entry.Select(func(e *menuEntry) string { return e.item.Extra })
	hotkey := entry.Select(func(e *menuEntry) string { return e.item.Hotkey })
	icon := entry.Select(func(e *menuEntry) *ui.SVG { return e.item.Icon })

	item := m.Item().Disabled(disabled)
	item.Style(
		menuItemTransition,
		theme.Style(func(tk *theme.Tokens) s.Attr {
			it := entry.Get().item
			attrs := []s.Attr{
				s.Padding(6, 12),
				s.MinHeight(32),
				s.Radius(tk.BorderRadiusSM),
				s.AlignSelf(s.Stretch),
				s.FontSize(14),
			}
			if it.Disabled {
				return s.Of(append(attrs,
					s.TextColor(tk.TextDisabled),
					s.Disabled(s.Opacity(0.5)),
				)...)
			}
			fg := tk.Text
			if it.Danger {
				fg = tk.Error
			}
			attrs = append(attrs,
				s.TextColor(fg),
				s.Pressed(s.Background(tk.FillSecondary)),
			)
			if it.Danger {
				attrs = append(attrs, s.Focused(s.Background(tk.ErrorBg)))
			} else {
				attrs = append(attrs, s.Focused(s.Background(tk.FillTertiary)))
			}
			return s.Of(attrs...)
		}),
	)
	item.OnClick(func() {
		if choose != nil {
			choose(entry.Peek().item.Key)
		}
	})
	item.Children(func() {
		ui.Row().Style(s.Grow(1), s.MinWidth(0)).Children(func() {
			ui.Show(func() bool { return icon.Get() != nil }, func() {
				ui.DynamicOn(icon.Get, func(svg *ui.SVG) {
					if svg == nil {
						return
					}
					ui.Icon(svg).Style(
						s.FontSize(14),
						s.MarginEnd(12),
						theme.Style(func(tk *theme.Tokens) s.Attr {
							it := entry.Get().item
							switch {
							case it.Disabled:
								return s.TextColor(tk.TextDisabled)
							case it.Danger:
								return s.TextColor(tk.Error)
							}
							return s.TextColor(tk.TextSecondary)
						}),
					)
				})
			})
			ui.Text(label).Style(s.Grow(1), s.MinWidth(0), s.SingleLine(true))
			ui.Show(func() bool { return extra.Get() != "" }, func() {
				ui.Text(extra).Style(
					s.Font("monospace"),
					s.FontSize(12),
					s.PaddingStart(16),
					s.SingleLine(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
				)
			})
			ui.Show(func() bool { return hotkey.Get() != "" }, func() {
				// The cap sits 5 DIPs from the row's top, bottom and end alike, so its glyphs line up
				// with the icon's 12 DIP inset; the negative margins keep it from growing the 32 DIP row.
				display.Hotkey(hotkey, display.HotkeyProps{Compact: true}).Style(s.MarginY(-2), s.MarginStart(16), s.MarginEnd(-7))
			})
		})
	})
	return item
}
