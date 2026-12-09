package nav

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type BurgerProps struct {
	// Items are the menu's rows, as List's: Key, Label, Icon, Disabled and Divider.
	Items []display.ListItem
	// Active is the Key of the page shown, its row filled.
	Active string
	// OnSelect gets the Key of the row clicked; the menu closes after.
	OnSelect func(key string)
	// Fullscreen covers the whole window with a header of its own and large rows without
	// icons, as a mobile site's menu, instead of a drawer under the app's header.
	Fullscreen bool
	// HeaderHeight is the height of the app's header the drawer opens under, or of the
	// fullscreen menu's own: 64 DIPs when zero.
	HeaderHeight float32
	// Footer builds actions at the bottom of the fullscreen menu, as Sign in.
	Footer func()
	// Size and Variant style the toggle, as ActionIcon's.
	Size    theme.Size
	Variant action.ActionIconVariant
}

// Burger is a mobile header's menu button: it opens a drawer of rows from the top while *opened
// is true and turns into a close button.
func Burger(opened *ui.Signal[bool], p BurgerProps) ui.Element {
	c := ui.Current()
	header := p.HeaderHeight
	if header <= 0 {
		header = 64
	}
	toggle := action.ActionIcon(lucide.Menu(), action.ActionIconProps{
		Size:    p.Size,
		Variant: p.Variant,
		TitleText: func() string {
			if opened.Get() {
				return l10n.TextOf(c, "menuClose")
			}
			return l10n.TextOf(c, "menuOpen")
		},
		IconSource: func() *ui.SVG {
			if opened.Get() {
				return lucide.X()
			}
			return lucide.Menu()
		},
	})
	toggle.Expanded(opened.Get)
	toggle.OnClick(func() { opened.Set(!opened.Peek()) })
	burgerPanel(opened, header, p)
	return toggle
}

func burgerRow(key int, it display.ListItem, current, large bool) ui.Element {
	b := ui.ButtonBase()
	b.Key(key)
	b.Label(it.Label)
	b.Disabled(it.Disabled)
	b.Style(
		s.Direction(s.Horizontal),
		s.Align(s.Center),
		s.Justify(s.Start),
		s.AlignSelf(s.Stretch),
		s.Cursor(s.CursorPointer),
		s.Disabled(s.Opacity(0.5), s.Cursor(s.CursorNotAllowed)),
	)
	if large {
		b.Style(
			s.MinHeight(48),
			s.PaddingX(8),
			s.Radius(12),
			s.FontSize(32),
			s.FontWeight(s.Semibold),
			s.LineHeight(1.15),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				if current {
					return s.TextColor(tk.Text)
				}
				if it.Disabled {
					return s.TextColor(tk.TextQuaternary)
				}
				return s.Of(
					s.TextColor(tk.TextQuaternary),
					s.Hover(s.TextColor(tk.Text), s.Background(tk.FillTertiary)),
				)
			}),
		)
		b.Children(func() { ui.Text(it.Label) })
		return b
	}
	b.Style(
		s.Height(52),
		s.Gap(14),
		s.PaddingX(16),
		s.Radius(999),
		s.FontSize(17),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			if current {
				return s.Of(
					s.Background(tk.Text),
					s.TextColor(tk.BgContainer),
					s.FontWeight(s.Semibold),
				)
			}
			if it.Disabled {
				return s.TextColor(tk.Text)
			}
			return s.Of(
				s.TextColor(tk.Text),
				s.Hover(s.Background(tk.FillTertiary)),
			)
		}),
	)
	b.Children(func() {
		if it.Icon != nil {
			ui.Icon(it.Icon).Style(s.FontSize(20))
		}
		ui.Text(it.Label).Style(s.SingleLine(true))
	})
	return b
}

func burgerPanel(opened *ui.Signal[bool], header float32, p BurgerProps) {
	slide := motion.Drawer(motion.Top)
	fade := motion.Backdrop()
	ui.Show(opened.Get, func() {
		top := header
		if p.Fullscreen {
			top = 0
		}
		ui.Overlay(func() {
			ui.Box().Style(
				s.Position(s.Absolute),
				s.Left(0), s.Right(0), s.Top(top), s.Bottom(0),
				ui.Animate(&ui.Transition{
					Animation:    fade.Animation,
					ExitDuration: fade.ExitDuration,
					ExitEase:     fade.ExitEase,
					Opacity:      true,
				}),
				s.Enter(s.Opacity(0)),
				s.Exit(s.Opacity(0)),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgMask) }),
			)
			frame := ui.Box().Style(
				s.Position(s.Absolute),
				s.Left(0), s.Right(0), s.Top(top), s.Bottom(0),
				s.Overflow(s.Clip),
			)
			frame.Children(func() {
				panel := ui.Column().Style(
					s.Width(s.Fill), s.Height(s.Fill),
					slide.Attr(),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Of(s.Background(tk.BgContainer), s.TextColor(tk.Text))
					}),
				)
				if p.Fullscreen {
					panel.Modal().Role(ui.RoleDialog)
				} else {
					panel.Role(ui.RoleNavigation)
				}
				// Absorb pointer hit-testing on blank panel space so clicks inside
				// the painted panel do not fall through to underlying page controls.
				panel.OnHover(func(bool) {})
				panel.OverlayShortcut(0, ui.KeyEscape, func() { opened.Set(false) })
				if !p.Fullscreen {
					panel.Style(s.Padding(8, 12))
				}
				panel.Children(func() { burgerContent(opened, header, p) })
			})
		})
	})
}

func burgerContent(opened *ui.Signal[bool], header float32, p BurgerProps) {
	if p.Fullscreen {
		ui.Row().Style(
			s.Height(header),
			s.PaddingX(12),
			s.Align(s.Center),
			s.Justify(s.End),
			s.NoShrink(true),
		).Children(func() {
			closeButton := action.ActionIcon(lucide.X(), action.ActionIconProps{
				Size:      p.Size,
				TitleText: l10n.Bind("menuClose"),
			})
			closeButton.OnClick(func() { opened.Set(false) })
		})
	}
	for i, it := range p.Items {
		if it.Divider {
			if !p.Fullscreen {
				ui.Box().Key(i).Style(
					s.Height(1),
					s.Margin(4, 16),
					s.AlignSelf(s.Stretch),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.Split) }),
				)
			}
			continue
		}
		row := burgerRow(i, it, it.Key == p.Active, p.Fullscreen)
		row.OnClick(func() {
			if p.OnSelect != nil {
				p.OnSelect(it.Key)
			}
			opened.Set(false)
		})
	}
	if p.Fullscreen && p.Footer != nil {
		ui.Spacer()
		ui.Row().Style(s.Padding(20), s.Gap(8)).Children(p.Footer)
	}
}
