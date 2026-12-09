package feedback

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type AlertType int

const (
	Info AlertType = iota
	Success
	Warning
	Error
	Secondary
)

type AlertVariant int

const (
	Soft AlertVariant = iota
	Outlined
	Plain
)

type AlertProps struct {
	// Type picks the color and icon.
	Type AlertType
	// Variant picks the surface: Soft tints it with the type's color, Outlined draws a border,
	// Plain shows no surface.
	Variant AlertVariant
	// Description shows under the title in secondary text, and makes the alert roomier.
	Description string
	// DescriptionText, when not nil, supplies the description instead, following what it reads.
	DescriptionText func() string
	// NoIcon hides the type's icon.
	NoIcon bool
	// Closed, if set, shows a close button, which sets it to true; the alert shows nothing while
	// it is true.
	Closed *ui.Signal[bool]
	// OnClose runs when the close button is clicked.
	OnClose func()
	// Selectable lets people select and copy the title and description, for a message they may
	// pass on, such as an error's details.
	Selectable bool
}

var closeTransition = ui.Animate(&ui.Transition{
	Animation: ui.Animation{Duration: 160 * time.Millisecond, Ease: motion.EaseOut},
	Colors:    true,
})

// Alert shows a message with the icon and color of its type. title follows a function, signal or
// memo of a string.
func Alert[L ui.StringValue](title L, p AlertProps) ui.Element {
	detailed := p.Description != "" || p.DescriptionText != nil
	glyph := float32(16)
	if detailed {
		glyph = 18
	}

	root := ui.Row().Role(alertRole(p.Type))
	root.Style(
		s.Gap(10),
		s.AlignSelf(s.Stretch),
		s.Align(s.Start),
		s.FontSize(14),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			accent, _, share, ring := alertTone(tk, p.Type)
			attrs := []s.Attr{s.Radius(tk.BorderRadius), s.TextColor(tk.Text)}
			switch {
			case p.Variant == Plain:
				attrs = append(attrs, s.Padding(2, 0))
			case detailed:
				attrs = append(attrs, s.Padding(12, 14))
			default:
				attrs = append(attrs, s.Padding(10, 12))
			}
			switch p.Variant {
			case Soft:
				attrs = append(attrs,
					s.Background(theme.Mix(tk.BgContainer, accent, share)),
					s.Shadow(s.BoxShadow{Spread: 1, Color: accent.Alpha(ring), Inset: true}),
				)
			case Outlined:
				attrs = append(attrs, s.Shadow(s.BoxShadow{Spread: 1, Color: tk.BorderSecondary, Inset: true}))
			}
			return s.Of(attrs...)
		}),
	)
	if p.Closed != nil {
		root.Hidden(func() bool { return p.Closed.Get() })
	}

	root.Children(func() {
		if !p.NoIcon {
			ui.Row().Style(s.Height(20), s.Align(s.Center), s.NoShrink(true)).Children(func() {
				ui.Icon(alertIcon(p.Type)).Style(
					s.FontSize(glyph),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						accent, _, _, _ := alertTone(tk, p.Type)
						return s.TextColor(accent)
					}),
				)
			})
		}
		ui.Column().Style(s.Grow(1), s.MinWidth(0)).Children(func() {
			heading := ui.Text(title)
			heading.Style(s.FontWeight(s.Medium), s.LineHeight(20.0/14))
			if p.Selectable {
				heading.Selectable()
			}
			if detailed {
				ui.Show(func() bool { return alertDescription(p) != "" }, func() {
					description := ui.Text(func() string { return alertDescription(p) })
					description.Style(
						s.FontSize(13),
						s.LineHeight(20.0/13),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
					)
					if p.Selectable {
						description.Selectable()
					}
				})
			}
		})
		if p.Closed != nil {
			b := closeButton()
			b.OnClick(func() {
				p.Closed.Set(true)
				if p.OnClose != nil {
					p.OnClose()
				}
			})
		}
	})
	return root
}

// alertDescription reads the description of an alert.
func alertDescription(p AlertProps) string {
	if p.DescriptionText != nil {
		return p.DescriptionText()
	}
	return p.Description
}

// alertRole returns the live region a type speaks through: errors and warnings interrupt, and the
// rest wait their turn.
func alertRole(t AlertType) ui.AccessRole {
	if t == Error || t == Warning {
		return ui.RoleAlert
	}
	return ui.RoleStatus
}

// alertTone returns the accent color of a type, its icon, and the share of the accent its soft
// surface takes and the alpha of its ring.
func alertTone(tk *theme.Tokens, t AlertType) (accent s.Color, icon func() *ui.SVG, share, ring float32) {
	switch t {
	case Success:
		return tk.Success, lucide.CircleCheck, 0.05, 0.14
	case Warning:
		return tk.Warning, lucide.TriangleAlert, 0.05, 0.14
	case Error:
		return tk.Error, lucide.CircleX, 0.05, 0.14
	case Secondary:
		return tk.TextSecondary, lucide.TriangleAlert, 0.04, 0.12
	}
	return tk.Info, lucide.Info, 0.05, 0.14
}

func alertIcon(t AlertType) *ui.SVG {
	_, icon, _, _ := alertTone(theme.Light(), t)
	return icon()
}

func closeButton() ui.Element {
	b := ui.ButtonBase().Label(l10n.Bind("close"))
	b.Style(
		s.Width(32),
		s.Height(32),
		s.MarginY(-6),
		s.MarginEnd(-4),
		s.NoShrink(true),
		s.Cursor(s.CursorPointer),
		closeTransition,
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(
				s.Radius(tk.BorderRadiusSM),
				s.TextColor(tk.TextTertiary),
				s.Hover(s.Background(tk.FillTertiary), s.TextColor(tk.Text)),
				s.Pressed(s.Scale(0.96)),
			)
		}),
	)
	b.Children(func() { ui.Icon(lucide.X()).Style(s.FontSize(16)) })
	return b
}
