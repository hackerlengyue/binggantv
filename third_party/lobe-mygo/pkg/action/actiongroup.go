package action

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/overlay"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type ActionGroupItem struct {
	// Key is what ActionGroupProps.OnChoose gets when the icon is clicked.
	Key string
	// Icon is the button's glyph; Label names it and shows as its tooltip.
	Icon  *ui.SVG
	Label string
	// Danger colors the glyph with the error color.
	Danger bool
	// Disabled keeps the icon from being clicked.
	Disabled bool
}

type ActionIconGroupVariant int

const (
	GroupFilled ActionIconGroupVariant = iota
	GroupOutlined
	GroupBorderless
)

type ActionGroupProps struct {
	// Items are the icons, in order.
	Items []ActionGroupItem
	// Menu, if set, adds a More icon at the end that opens a menu of these items.
	Menu []overlay.MenuItem
	// Variant picks the group's surface: Filled tints it, Outlined borders it on the container
	// color, Borderless shows a fill only under the pointer.
	Variant ActionIconGroupVariant
	// Size sets the icons' size, as ActionIcon's.
	Size theme.Size
	// Vertical stacks the icons in a column.
	Vertical bool
	// Disabled dims the group and keeps its icons and menu from being used.
	Disabled bool
	// Shadow lifts the group with a soft layered shadow in the border colors.
	Shadow bool
	// OnChoose runs with the Key of the icon or menu item clicked.
	OnChoose func(key string)
}

// ActionIconGroupProps is the former name of ActionGroupProps.
type ActionIconGroupProps = ActionGroupProps

// ActionGroup shows a row of icon buttons on one surface, as the actions under a message, with
// an optional More menu; it runs p.OnChoose with the Key of the icon or menu item clicked.
func ActionGroup(p ActionGroupProps) ui.Element {
	root := ui.Row()
	root.Style(
		s.Padding(2),
		s.Align(s.Center),
		s.AlignSelf(s.Start),
		s.MinWidth(0),
		s.MaxWidth(s.Percent(100)),
		s.Shrink(1),
		s.Overflow(s.Clip),
		s.Disabled(s.Cursor(s.CursorNotAllowed)),
		buttonTransition,
		theme.Style(func(tk *theme.Tokens) s.Attr {
			attrs := []s.Attr{s.Radius(tk.BorderRadius)}
			switch p.Variant {
			case GroupOutlined:
				attrs = append(attrs, s.BorderWidth(1), s.BorderColor(tk.BorderSecondary), s.Background(tk.BgContainer))
			case GroupBorderless:
				attrs = append(attrs, s.Hover(s.Background(tk.FillTertiary)))
			default:
				attrs = append(attrs, s.Background(tk.FillTertiary))
			}
			if p.Shadow {
				attrs = append(attrs, s.Shadow([]s.BoxShadow{
					{Y: 1, Blur: 0, Spread: -1, Color: tk.Border},
					{Y: 1, Blur: 2, Spread: -0.5, Color: tk.Border},
					{Y: 2, Blur: 2, Spread: -1, Color: tk.BorderSecondary},
					{Y: 3, Blur: 6, Spread: -4, Color: tk.BorderSecondary},
				}))
			}
			return s.Of(attrs...)
		}),
	)
	if p.Vertical {
		root.Style(s.Direction(s.Vertical))
	}
	if p.Disabled {
		root.Disabled(true)
	}

	icon := ActionIconProps{Size: p.Size}
	open := ui.NewSignal(false)
	root.Children(func() {
		for _, it := range p.Items {
			ip := icon
			ip.Danger, ip.Title = it.Danger, it.Label
			ActionIcon(it.Icon, ip).
				Key(it.Key).
				Disabled(!p.Disabled && it.Disabled).
				OnClick(func() { choose(p.OnChoose, it.Key) })
		}
		if len(p.Menu) > 0 {
			mp := icon
			mp.TitleText = l10n.Bind("more")
			mp.ActiveWhen = open.Get
			overlay.DropdownMenu(open, overlay.DropdownMenuProps{
				Items:    p.Menu,
				OnChoose: func(key string) { choose(p.OnChoose, key) },
			}, func(t ui.Element) {
				StyleActionIcon(t, lucide.Ellipsis(), mp)
			})
		}
	})
	return root
}

// ActionIconGroup shows ActionGroup, keeping the name it had before.
func ActionIconGroup(p ActionGroupProps) ui.Element { return ActionGroup(p) }

func choose(fn func(key string), key string) {
	if fn != nil {
		fn(key)
	}
}
