package display

import (
	"hash/fnv"
	"strings"
	"unicode"
	"unicode/utf8"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type AvatarShape int

const (
	AvatarSquare AvatarShape = iota
	AvatarCircle
)

type AvatarFallback int

const (
	AvatarMarble AvatarFallback = iota
	AvatarText
)

type AvatarProps struct {
	// Size is the width and height: 48 DIPs when zero.
	Size float32
	// Shape rounds the corners by a sixth of the size, or makes the avatar a circle.
	Shape AvatarShape
	// Image shows instead of the text, covering the avatar.
	Image ui.ImageSource
	// Fallback is what a name shows without an Image: marbled colors seeded by the name, the same
	// for the same name, or its first two letters.
	Fallback AvatarFallback
	// Full shows all of the text in the AvatarText fallback, not only its first two letters.
	Full bool
	// Background fills the avatar, and the text takes the color that reads on it.
	Background s.Color
}

var avatarPalette = []s.Color{s.Hex("#383838"), s.Hex("#7858f9"), s.Hex("#f8f7bf"), s.Hex("#ffdd1f"), s.Hex("#f88c13")}

// Avatar shows a user or an agent: an Image, an emoji, or a name drawn as the Fallback says.
func Avatar(avatar string, p AvatarProps) ui.Element {
	size := p.Size
	if size == 0 {
		size = 48
	}
	emoji := isEmoji(avatar)
	root := ui.Row()
	root.Style(
		s.Width(size),
		s.Height(size),
		s.NoShrink(true),
		s.Align(s.Center),
		s.Justify(s.Center),
		s.Overflow(s.Clip),
	)
	switch {
	case p.Shape == AvatarCircle:
		root.Style(s.Radius(size / 2))
	case size < 24:
		root.Style(s.Radius(size * 0.33))
	default:
		root.Style(s.Radius(max(size/6, 2)))
	}
	root.Unselectable()
	root.Style(theme.Style(func(tk *theme.Tokens) s.Attr {
		bg := p.Background
		if !bg.IsSet() && !emoji {
			bg = tk.Border
		}
		if !bg.IsSet() {
			return s.Attr{}
		}
		return s.Background(bg)
	}))

	active := ui.Current().WindowActive()
	root.Children(func() {
		switch {
		case p.Image != nil:
			ui.Image(func() ui.ImageSource { return p.Image }).Fit(ui.Cover).
				Style(s.Width(s.Fill), s.Height(s.Fill))
		case emoji:
			scale := float32(0.8)
			if p.Background.IsSet() {
				scale *= 0.85
			}
			ui.Text(avatar).Style(s.FontSize(size*scale), s.LineHeight(1), s.SingleLine(true))
		case p.Fallback == AvatarText:
			text := strings.ToUpper(avatar)
			if !p.Full {
				text = string([]rune(text)[:min(2, utf8.RuneCountInString(text))])
			}
			ui.Text(text).Style(
				s.FontSize(size*0.5),
				s.FontWeight(s.Bold),
				s.LineHeight(1),
				s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr {
					bg := p.Background
					if !bg.IsSet() && !emoji {
						bg = tk.Border
					}
					return s.TextColor(readable(bg, tk, active.Get()))
				}),
			)
		default:
			marble(avatar, size)
		}
	})
	return root
}

func isEmoji(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return r >= 0x1F000 || unicode.Is(unicode.So, r)
}

func resolveAvatarColor(bg s.Color, tk *theme.Tokens, active bool) s.Color {
	if !bg.Themed() {
		return bg
	}
	th := tk.Theme()
	if !active && th.InactiveAccent.IsSet() {
		a := th.Resolve(th.InactiveAccent)
		sel := a
		sel.A = th.Resolve(th.Selection).A
		th.Accent, th.AccentHover, th.AccentPressed = a, a, a
		th.Selection = sel
	}
	return th.Resolve(bg)
}

func readable(bg s.Color, tk *theme.Tokens, active bool) s.Color {
	// A symbolic background (Palette, LightDark) has no color in its fields
	// until the theme resolves it, including inactive-window accent dimming.
	bg = resolveAvatarColor(bg, tk, active)
	if bg.A == 0 {
		bg = tk.BgLayout
	} else if bg.A < 255 {
		a := float32(bg.A) / 255
		inv := 1 - a
		bg = s.RGB(
			uint8(float32(bg.R)*a+float32(tk.BgLayout.R)*inv+0.5),
			uint8(float32(bg.G)*a+float32(tk.BgLayout.G)*inv+0.5),
			uint8(float32(bg.B)*a+float32(tk.BgLayout.B)*inv+0.5),
		)
	}
	if luminance(bg) > 0.4 {
		return s.RGB(0, 0, 0)
	}
	return s.RGB(255, 255, 255)
}

func luminance(c s.Color) float32 {
	return (0.2126*float32(c.R) + 0.7152*float32(c.G) + 0.0722*float32(c.B)) / 255
}

func marble(seed string, size float32) {
	h := fnv.New32a()
	h.Write([]byte(seed))
	n := h.Sum32()
	pick := func(i uint32) s.Color { return avatarPalette[(n>>(i*3)+i)%uint32(len(avatarPalette))] }
	unit := func(i uint32) float32 { return float32((n>>(i*4))&0xf)/15 - 0.5 }
	base, a, b := pick(0), pick(1), pick(2)
	if a == base {
		a = avatarPalette[(n+1)%uint32(len(avatarPalette))]
	}
	if b == a {
		b = avatarPalette[(n+2)%uint32(len(avatarPalette))]
	}
	blur := size * 7 / 80
	ui.Box().Style(s.Position(s.Absolute), s.Width(s.Fill), s.Height(s.Fill), s.Background(base))
	ui.Box().Style(s.Position(s.Absolute), s.Width(size*0.9), s.Height(size*1.1), s.Radius(size*0.45), s.Background(a),
		s.Left(size*(0.35+0.3*unit(1))), s.Top(size*(-0.2+0.3*unit(2))), s.Rotate(180*unit(3)), s.Blur(blur), marbleBlur)
	ui.Box().Style(s.Position(s.Absolute), s.Width(size*0.8), s.Height(size*0.7), s.Radius(size*0.35), s.Background(b),
		s.Left(size*(-0.15+0.3*unit(4))), s.Top(size*(0.4+0.3*unit(5))), s.Rotate(180*unit(6)), s.Blur(blur), marbleBlur)
}

// marbleBlur brings the motion engine that paints s.Blur: MyGo 1.0 links blur to transitions, so a
// blurred layer of an app that makes none would paint sharp.
var marbleBlur = ui.Animate(&ui.Transition{})
