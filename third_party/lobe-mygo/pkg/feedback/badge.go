package feedback

import (
	"strconv"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type BadgeStatus int

const (
	BadgeDefault BadgeStatus = iota
	BadgeSuccess
	BadgeProcessing
	BadgeError
	BadgeWarning
)

type BadgeProps struct {
	// Count shows on the top right corner of the content; zero hides it unless ShowZero.
	Count int
	// OverflowCount caps the count shown, as "99+": 99 when zero.
	OverflowCount int
	// ShowZero shows a count of zero.
	ShowZero bool
	// Dot shows an 8 DIP dot instead of the count.
	Dot bool
	// Small makes the count 14 DIPs tall instead of 18.
	Small bool
	// Color fills the count or the dot: the error color when unset.
	Color s.Color
	// Status colors the status dot shown when the badge has no content; Processing pulses.
	Status BadgeStatus
	// Text shows beside the status dot.
	Text string
	// TextSource, when not nil, supplies the text instead, following what it reads.
	TextSource func() string
}

var badgePulse = 1200 * time.Millisecond

// Badge shows a count or a dot on the top right corner of what content builds, or, without
// content, a status dot beside p.Text.
func Badge(p BadgeProps, content func()) ui.Element {
	if content == nil {
		return badgeStatus(p)
	}
	root := ui.Box().Style(s.AlignSelf(s.Start), s.NoShrink(true))
	root.Children(func() {
		content()
		if !p.Dot && p.Count == 0 && !p.ShowZero {
			return
		}
		pill := ui.Row().IgnoreInput(true)
		pill.Style(
			s.Position(s.Absolute),
			s.Top(0),
			s.Right(0),
			s.TranslatePercent(50, -50),
			s.Align(s.Center),
			s.Justify(s.Center),
			s.TextColor(s.RGB(255, 255, 255)),
			s.FontWeight(s.Medium),
			s.FontFeatures("tnum"),
			s.Font("monospace"),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				bg := p.Color
				if !bg.IsSet() {
					bg = tk.Error
				}
				return s.Background(bg)
			}),
		)
		if p.Dot {
			pill.Style(s.Width(8), s.Height(8), s.Radius(4))
			return
		}
		h := float32(18)
		if p.Small {
			h = 14
		}
		limit := p.OverflowCount
		if limit <= 0 {
			limit = 99
		}
		text := strconv.Itoa(p.Count)
		if p.Count > limit {
			text = strconv.Itoa(limit) + "+"
		}
		pill.Style(
			s.Height(h),
			s.MinWidth(h),
			s.PaddingX(5),
			s.Radius(h/2),
			s.FontSize(11),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Shadow(s.BoxShadow{Spread: 1.5, Color: tk.BgContainer})
			}),
		)
		pill.Children(func() {
			ui.Text(text).Style(s.SingleLine(true), s.LineHeight(1))
		})
	})
	return root
}

func badgeStatus(p BadgeProps) ui.Element {
	color := func(tk *theme.Tokens) s.Color {
		if p.Color.IsSet() {
			return p.Color
		}
		switch p.Status {
		case BadgeSuccess:
			return tk.Success
		case BadgeProcessing:
			return tk.Info
		case BadgeError:
			return tk.Error
		case BadgeWarning:
			return tk.Warning
		}
		return tk.TextQuaternary
	}
	root := ui.Row().Style(s.Gap(8), s.Align(s.Center), s.AlignSelf(s.Start))
	root.Children(func() {
		dot := ui.Box().IgnoreInput(true)
		dot.Style(
			s.Width(6),
			s.Height(6),
			s.Radius(3),
			s.NoShrink(true),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(color(tk)) }),
		)
		if p.Status == BadgeProcessing {
			pulse := ui.Loop(badgePulse, ui.EaseOut)
			dot.Children(func() {
				ui.Box().IgnoreInput(true).Style(
					s.Position(s.Absolute),
					s.Left(-1),
					s.Top(-1),
					s.Width(8),
					s.Height(8),
					s.Radius(4),
					s.BorderWidth(1),
					s.Dynamic(func() s.Attr {
						t := pulse.Get()
						return s.Of(s.Scale(1+1.4*t), s.Opacity(1-t))
					}),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.BorderColor(color(tk)) }),
				)
			})
		}
		text := p.Text
		if p.TextSource != nil {
			ui.Text(p.TextSource).Style(
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
			)
			return
		}
		if text != "" {
			ui.Text(text).Style(
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
			)
		}
	})
	return root
}
