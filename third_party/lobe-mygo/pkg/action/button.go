package action

import (
	"reflect"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type ButtonVariant int

const (
	Default ButtonVariant = iota
	Primary
	Dashed
	Filled
	Text
	Link
)

type ButtonProps struct {
	// Variant picks the surface: Primary fills with the primary color, Default and Dashed sit on
	// the container with a border, Filled uses a neutral fill, Text and Link have no surface.
	Variant ButtonVariant
	// Size sets the height (24, 32 or 40), padding, font size and corner radius.
	Size theme.Size
}

type buttonMetrics struct {
	height, paddingX, fontSize float32
}

// buttonTransition animates the colors of a button as its state or the appearance changes.
var buttonTransition = ui.Animate(&ui.Transition{
	Animation: ui.Animation{Duration: 160 * time.Millisecond, Ease: ui.CubicBezier(0.32, 0.72, 0, 1)},
	Colors:    true,
})

// Button shows a button with label, which follows a function, signal or memo of a string.
func Button[L ui.StringValue](label L, p ButtonProps) ui.Element {
	return StyleButton(ui.ButtonBase(), label, p)
}

// StyleButton gives b, a button of any kind, as a menu's trigger (ui.MenuBase), the look of Button
// with label. It styles the element it is given and installs no control of its own.
func StyleButton[L ui.StringValue](b ui.Element, label L, p ButtonProps) ui.Element {
	m := buttonSize(p.Size)
	b.Style(
		s.Height(m.height),
		s.PaddingX(m.paddingX),
		s.Gap(6),
		s.MinWidth(0),
		s.MaxWidth(s.Percent(100)),
		s.Overflow(s.Clip),
		s.FontSize(m.fontSize),
		s.FontWeight(s.Medium),
		s.Cursor(s.CursorPointer),
		s.Disabled(s.Cursor(s.CursorNotAllowed)),
		buttonTransition,
		theme.Style(func(tk *theme.Tokens) s.Attr {
			attrs := []s.Attr{
				s.Radius(buttonRadius(tk, p.Size)),
				s.BorderWidth(1),
			}
			switch p.Variant {
			case Dashed:
				attrs = append(attrs, s.BorderStyle(s.Dashed))
			case Link:
				attrs = append(attrs, s.PaddingX(0))
			}
			return s.Of(append(attrs, buttonColorAttrs(tk, p.Variant)...)...)
		}),
	)
	if !staticEmpty(label) {
		b.Children(func() { ui.Text(label).Style(s.SingleLine(true), s.MinWidth(0)).TooltipTruncated() })
	}
	return b
}

// staticEmpty reports whether v is the empty string itself, not a function, signal or memo that
// may say something else later.
func staticEmpty[V ui.StringValue](v V) bool {
	rv := reflect.ValueOf(v)
	return rv.Kind() == reflect.String && rv.Len() == 0
}

func buttonSize(s theme.Size) buttonMetrics {
	switch s {
	case theme.Small:
		return buttonMetrics{24, 8, 12}
	case theme.Large:
		return buttonMetrics{40, 16, 14}
	default:
		return buttonMetrics{32, 14, 13}
	}
}

func buttonRadius(tk *theme.Tokens, s theme.Size) float32 {
	switch s {
	case theme.Small, theme.Middle:
		return tk.BorderRadiusSM
	}
	return tk.BorderRadius
}

type buttonState int

const (
	buttonRest buttonState = iota
	buttonHover
	buttonActive
)

// buttonColorAttrs returns the colors of a button in each of its states, as the style states
// Hover and Pressed show them.
func buttonColorAttrs(tk *theme.Tokens, v ButtonVariant) []s.Attr {
	restBg, restBorder, restFg := buttonColors(tk, v, buttonRest)
	hoverBg, hoverBorder, hoverFg := buttonColors(tk, v, buttonHover)
	pressBg, pressBorder, pressFg := buttonColors(tk, v, buttonActive)
	return []s.Attr{
		s.Background(restBg),
		s.BorderColor(restBorder),
		s.TextColor(restFg),
		s.Hover(s.Background(hoverBg), s.BorderColor(hoverBorder), s.TextColor(hoverFg)),
		s.Pressed(s.Background(pressBg), s.BorderColor(pressBorder), s.TextColor(pressFg)),
	}
}

func buttonColors(tk *theme.Tokens, v ButtonVariant, st buttonState) (bg, border, fg s.Color) {
	pick := func(rest, hover, active s.Color) s.Color {
		switch st {
		case buttonActive:
			return active
		case buttonHover:
			return hover
		}
		return rest
	}
	switch v {
	case Primary:
		c := pick(tk.Primary, tk.PrimaryHover, tk.PrimaryActive)
		return c, c, tk.PrimaryForeground
	case Filled:
		return pick(tk.FillTertiary, tk.FillSecondary, tk.Fill), s.Transparent, tk.Text
	case Text:
		return pick(s.Transparent, tk.FillSecondary, tk.FillSecondary), s.Transparent, tk.Text
	case Link:
		return s.Transparent, s.Transparent, pick(tk.Primary, tk.PrimaryHover, tk.PrimaryHover)
	default:
		bg = pick(tk.BgContainer, layer(tk.BgContainer, tk.FillTertiary), layer(tk.BgContainer, tk.FillSecondary))
		border = tk.Border
		if st != buttonRest {
			border = theme.Mix(tk.Border, tk.Text, 0.08)
		}
		return bg, border, tk.Text
	}
}

func layer(base, top s.Color) s.Color {
	return base.Mix(s.RGB(top.R, top.G, top.B), float32(top.A)/255)
}
