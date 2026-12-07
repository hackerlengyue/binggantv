package layout

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type GuideCardProps struct {
	// Title and Desc are what the card says, the title bold above the description.
	Title, Desc string
	// Cover is a picture across the top of the card, CoverWidth wide (the card's width when
	// zero) and CoverHeight tall (its own height when zero).
	Cover                   ui.ImageSource
	CoverWidth, CoverHeight float32
	// Variant picks the surface: Filled is a soft gradient, Outlined a border, Borderless none.
	Variant BlockVariant
	// Shadow lifts the card with a soft shadow.
	Shadow bool
	// NoClose leaves out the close button.
	NoClose bool
	// OnClose runs when the close button hides the card.
	OnClose func()
}

// GuideCard is a dismissible tip, as a feature's introduction: a cover, a title and a
// description; the close button hides it for good.
func GuideCard(p GuideCardProps) ui.Element {
	closed := ui.NewSignal(false)
	wrap := ui.Box().Hidden(func() bool { return closed.Get() })
	wrap.Children(func() {
		root := ui.Column()
		root.Style(theme.Style(func(tk *theme.Tokens) s.Attr {
			attrs := []s.Attr{
				s.Radius(tk.BorderRadiusLG),
				s.Overflow(s.Clip),
			}
			return s.Of(append(attrs, guideCardAttrs(tk, p.Variant)...)...)
		}))
		if p.Shadow {
			root.Style(theme.ElevateAttr(theme.BoxShadowSecondary))
		}
		root.Children(func() {
			if p.Cover != nil {
				img := ui.Image(func() ui.ImageSource { return p.Cover }).Fit(ui.Cover)
				if p.CoverWidth > 0 {
					img.Style(s.Width(p.CoverWidth), s.AlignSelf(s.Center))
				} else {
					img.Style(s.Width(s.Fill))
				}
				if p.CoverHeight > 0 {
					img.Style(s.Height(p.CoverHeight))
				}
			}
			ui.Column().Style(s.Padding(16), s.Gap(8)).Children(func() {
				if p.Title != "" {
					ui.Text(p.Title).Style(s.FontSize(16), s.FontWeight(s.Bold))
				}
				if p.Desc != "" {
					ui.Text(p.Desc).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.TextColor(tk.TextDescription)
					}))
				}
			})
			if !p.NoClose {
				close := action.ActionIcon(lucide.X(), action.ActionIconProps{Size: theme.Small})
				close.Label(l10n.Text("close"))
				close.Style(s.Position(s.Absolute), s.Top(8), s.Right(8))
				close.OnClick(func() {
					closed.Set(true)
					if p.OnClose != nil {
						p.OnClose()
					}
				})
			}
		})
	})
	return wrap
}

// guideCardAttrs returns the surface of each of the card's variants.
func guideCardAttrs(tk *theme.Tokens, v BlockVariant) []s.Attr {
	switch v {
	case BlockOutlined:
		return []s.Attr{
			s.BorderWidth(1),
			s.BorderColor(tk.BorderSecondary),
			s.Background(tk.BgContainer),
		}
	case BlockBorderless:
		return nil
	default:
		from, to := tk.FillQuaternary, tk.FillTertiary
		if tk.Dark {
			from, to = to, from
		}
		return []s.Attr{ui.GradientFill(ui.LinearGradient{From: from, To: to, Angle: 180})}
	}
}
