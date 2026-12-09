package theme

import (
	"math"

	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// Mix returns c mixed t of the way toward o, as CSS's color-mix does:
// in premultiplied alpha, so that a color mixed into a transparent one
// keeps its hue as its alpha falls. Both colors are concrete tokens, not
// style.Palette colors, which blend as black.
func Mix(c, o style.Color, t float32) style.Color {
	t = max(0, min(t, 1))
	ca, oa := float64(c.A)/255, float64(o.A)/255
	a := ca*(1-float64(t)) + oa*float64(t)
	if a == 0 {
		return style.Transparent
	}
	ch := func(x, y uint8) uint8 {
		v := (float64(x)*ca*(1-float64(t)) + float64(y)*oa*float64(t)) / a
		return uint8(math.Round(v))
	}
	m := style.RGBA(ch(c.R, o.R), ch(c.G, o.G), ch(c.B, o.B), float32(a))
	m.A = uint8(math.Round(a * 255))
	return m
}

func (t *Tokens) FillBorder() style.Color {
	if t.Dark {
		return t.FillSecondary
	}
	return t.Fill
}

func (t *Tokens) FillBorderStrong() style.Color {
	if t.Dark {
		return t.Fill
	}
	return Mix(t.Fill, t.Text, 0.15)
}

// inactiveAccent returns what the accent fades to in a window not drawn
// active, as MyGo derived a zero InactiveAccent before 1.0: a gray 55% of the
// way from PrimaryForeground toward black or white, whichever stands out from
// it. 1.0 keeps the accent for a zero InactiveAccent, so the Lobe themes set
// it here.
func (t *Tokens) inactiveAccent() style.Color {
	far := style.RGB(0, 0, 0)
	if grayOf(t.PrimaryForeground) <= 127 {
		far = style.RGB(255, 255, 255)
	}
	return t.PrimaryForeground.Mix(far, 0.55)
}

func grayOf(c style.Color) uint8 {
	return uint8(0.2126*float32(c.R) + 0.7152*float32(c.G) + 0.0722*float32(c.B) + 0.5)
}

// Theme maps the tokens onto a MyGo theme, which styles name through
// style.Palette and whose metrics the native widgets take.
func (t *Tokens) Theme() *ui.Theme {
	return &ui.Theme{
		Dark:            t.Dark,
		Background:      t.BgLayout,
		Surface:         t.FillTertiary,
		SurfaceHover:    t.FillSecondary,
		SurfacePressed:  t.Fill,
		Border:          t.FillBorder(),
		BorderStrong:    t.FillBorderStrong(),
		Text:            t.Text,
		TextMuted:       t.TextSecondary,
		Accent:          t.Primary,
		AccentHover:     t.PrimaryHover,
		AccentPressed:   t.PrimaryActive,
		AccentText:      t.PrimaryForeground,
		InactiveAccent:  t.inactiveAccent(),
		Danger:          t.Error,
		Warning:         t.Warning,
		Success:         t.Success,
		Selection:       t.Yellow9,
		Focus:           t.Info.Alpha(0.9),
		FocusRingWidth:  2,
		FocusRingOffset: 2,
		Scrollbar:       t.TextQuaternary,
		ScrollbarWidth:  6,
		Radius:          t.BorderRadius,
		Spacing:         4,
		FontSize:        t.FontSize,
	}
}
