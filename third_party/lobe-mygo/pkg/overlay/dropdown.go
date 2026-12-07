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

// menuRows makes the menu's rows, following an ItemsSource as it changes.
func menuRows(m *ui.MenuParts, p DropdownMenuProps) {
	ui.Dynamic(func() {
		items := p.Items
		if p.ItemsSource != nil {
			items = p.ItemsSource()
		}
		for i, it := range items {
			if it.Divider {
				m.Separator().Key(i).Style(
					s.Height(1),
					s.Margin(4, 0),
					s.AlignSelf(s.Stretch),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.Border) }),
				)
				continue
			}
			key := any(it.Key)
			if it.Key == "" {
				key = i
			}
			menuItem(m, it, p.OnChoose).Key(key)
		}
	})
}

func menuItem(m *ui.MenuParts, it MenuItem, choose func(string)) ui.Element {
	item := m.Item().Disabled(it.Disabled)
	item.Style(
		menuItemTransition,
		theme.Style(func(tk *theme.Tokens) s.Attr {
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
			choose(it.Key)
		}
	})
	item.Children(func() {
		ui.Row().Style(s.Grow(1)).Children(func() {
			if it.Icon != nil {
				ui.Icon(it.Icon).Style(
					s.FontSize(14),
					s.Margin(0, 12, 0, 0),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						switch {
						case it.Disabled:
							return s.TextColor(tk.TextDisabled)
						case it.Danger:
							return s.TextColor(tk.Error)
						}
						return s.TextColor(tk.TextSecondary)
					}),
				)
			}
			ui.Text(it.Label).Style(s.Grow(1), s.SingleLine(true))
			if it.Extra != "" {
				ui.Text(it.Extra).Style(
					s.Font("monospace"),
					s.FontSize(12),
					s.Padding(0, 0, 0, 16),
					s.SingleLine(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
				)
			}
			if it.Hotkey != "" {
				// The cap sits 5 DIPs from the row's top, bottom and end alike, so its glyphs line up
				// with the icon's 12 DIP inset; the negative margins keep it from growing the 32 DIP row.
				display.Hotkey(it.Hotkey, display.HotkeyProps{Compact: true}).Style(s.Margin(-2, -7, -2, 16))
			}
		})
	})
	return item
}
