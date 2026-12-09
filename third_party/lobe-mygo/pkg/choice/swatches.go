package choice

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/overlay"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type ColorSwatch struct {
	// Color is the swatch's color; a fully transparent one shows a checkerboard.
	Color s.Color
	// Title names the color in a tooltip and to assistive technology.
	Title string
	// TitleText, when not nil, supplies the title in place of Title, following what it reads.
	TitleText func() string
}

type ColorSwatchesProps struct {
	// Colors are the swatches, in order.
	Colors []ColorSwatch
	// Size is a swatch's side in DIPs: 24 when zero.
	Size float32
	// Square rounds the swatches' corners instead of making them circles.
	Square bool
	// EnableColorPicker adds a button opening a ColorPicker for a color of one's own, which then
	// shows as a swatch of its own after the others.
	EnableColorPicker bool
	// Alpha lets the color picker choose the opacity too.
	Alpha bool
}

// ColorSwatches chooses one of p.Colors into *value from a row of swatches; the chosen one shows a
// check. The arrows move among them.
func ColorSwatches(value *ui.Signal[s.Color], p ColorSwatchesProps) ui.Element {
	size := p.Size
	if size <= 0 {
		size = 24
	}
	swatchRadius := func(tk *theme.Tokens) float32 {
		if p.Square {
			return tk.BorderRadius
		}
		return size / 2
	}
	swatches := p.Colors
	active := ui.Current().WindowActive()
	return ui.RadioGroup(func() {
		for i, sw := range swatches {
			sw := sw
			read := func() string {
				if sw.TitleText != nil {
					return sw.TitleText()
				}
				return sw.Title
			}
			b := ui.RadioBase(value, sw.Color)
			b.Key(i)
			b.Label(read)
			b.Style(
				s.Width(size),
				s.Height(size),
				s.Align(s.Center),
				s.Justify(s.Center),
				s.NoShrink(true),
				s.Cursor(s.CursorPointer),
				checkboxTransition,
				theme.Style(func(tk *theme.Tokens) s.Attr {
					radius := swatchRadius(tk)
					attrs := []s.Attr{s.Radius(radius)}
					if resolveSwatchColor(sw.Color, tk, active.Get()).A == 0 {
						attrs = append(attrs, s.Background(tk.BgContainer), s.Overflow(s.Clip))
					} else {
						attrs = append(attrs, s.Background(sw.Color))
					}
					ring := tk.FillSecondary
					if value.Get() == sw.Color {
						ring = tk.Fill
					}
					attrs = append(attrs, s.Shadow(s.BoxShadow{Spread: 1, Color: ring, Inset: true}))
					attrs = append(attrs, s.GroupHover(s.Shadow(s.BoxShadow{Spread: 2, Color: tk.Text})))
					return s.Of(attrs...)
				}),
			).Group()
			if sw.Title != "" || sw.TitleText != nil {
				overlay.Tooltip(b, read, overlay.TooltipProps{})
			}
			b.Children(func() {
				if sw.Color.A == 0 || sw.Color.Themed() {
					checkerboard(size / 2).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
						if resolveSwatchColor(sw.Color, tk, active.Get()).A == 0 {
							return s.Opacity(1)
						}
						return s.Opacity(0)
					}))
				}
				ui.Show(func() bool { return value.Get() == sw.Color }, func() {
					ui.Icon(lucide.Check()).Style(
						s.FontSize(14),
						theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.TextColor(checkColor(sw.Color, tk, active.Get()))
						}),
					)
				})
			})
		}
		if p.EnableColorPicker {
			customPicker(value, p, size, swatchRadius, active)
		}
	}).Style(
		s.Direction(s.Horizontal),
		s.Wrap(true),
		s.Gap(6),
	)
}

func customPicker(value *ui.Signal[s.Color], p ColorSwatchesProps, size float32, radiusOf func(*theme.Tokens) float32, active ui.Reader[bool]) {
	presets := make([]s.Color, len(p.Colors))
	for i, sw := range p.Colors {
		presets[i] = sw.Color
	}
	picker := ColorPickerProps{Alpha: p.Alpha, Presets: presets}
	isCustom := func() bool {
		v := value.Get()
		if v == (s.Color{}) {
			return false
		}
		for _, sw := range p.Colors {
			if sw.Color == v {
				return false
			}
		}
		return true
	}
	title := l10n.Bind("colorCustom")

	ui.Box().Style(
		s.Width(1),
		s.Height(size*0.75),
		s.Margin(0, 2),
		s.AlignSelf(s.Center),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.FillSecondary) }),
	)
	ui.Show(isCustom, func() {
		chip := ui.ButtonBase()
		chip.Key("custom")
		chip.Label(func() string { return formatHex(value.Get()) })
		chip.Style(
			s.Width(size),
			s.Height(size),
			s.Overflow(s.Clip),
			s.Align(s.Center),
			s.Justify(s.Center),
			s.NoShrink(true),
			s.Cursor(s.CursorPointer),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(
					s.Radius(radiusOf(tk)),
					s.Shadow(s.BoxShadow{Spread: 1, Color: tk.Fill, Inset: true}),
					s.GroupHover(s.Shadow(s.BoxShadow{Spread: 2, Color: tk.Text})),
				)
			}),
		).Group()
		chip.Children(func() {
			checkerboard(4).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				if resolveSwatchColor(value.Get(), tk, active.Get()).A < 255 {
					return s.Opacity(1)
				}
				return s.Opacity(0)
			}))
			ui.Box().Style(
				s.Position(s.Absolute),
				s.Left(0), s.Top(0), s.Right(0), s.Bottom(0),
				s.Background(func() s.Color { return value.Get() }),
			).IgnoreInput(true)
			ui.Box().Style(
				s.Position(s.Absolute),
				s.Left(0), s.Top(0), s.Right(0), s.Bottom(0),
				s.Align(s.Center),
				s.Justify(s.Center),
			).IgnoreInput(true).Children(func() {
				ui.Icon(lucide.Check()).Style(
					s.FontSize(14),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.TextColor(checkColor(value.Get(), tk, active.Get()))
					}),
					s.GroupHover(s.Opacity(0)),
				)
			})
			ui.Box().Style(
				s.Position(s.Absolute),
				s.Left(0), s.Top(0), s.Right(0), s.Bottom(0),
				s.Align(s.Center),
				s.Justify(s.Center),
			).IgnoreInput(true).Children(func() {
				ui.Icon(lucide.Pencil()).Style(
					s.FontSize(12),
					s.Opacity(0),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.TextColor(checkColor(value.Get(), tk, active.Get()))
					}),
					s.GroupHover(s.Opacity(1)),
				)
			})
		})
		ColorPopover(chip, value, picker)
	})

	add := ui.ButtonBase()
	add.Key("add")
	add.Label(title)
	add.Style(
		s.Width(size),
		s.Height(size),
		s.Align(s.Center),
		s.Justify(s.Center),
		s.NoShrink(true),
		s.Cursor(s.CursorPointer),
		s.TextColor(s.RGB(255, 255, 255)),
		ui.GradientFill(ui.ConicGradient{Stops: hueTurn}),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(
				s.Radius(radiusOf(tk)),
				s.Shadow(s.BoxShadow{Spread: 1, Color: tk.FillSecondary, Inset: true}),
				s.GroupHover(s.Shadow(s.BoxShadow{Spread: 2, Color: tk.Text})),
			)
		}),
	).Group()
	overlay.Tooltip(add, title, overlay.TooltipProps{})
	add.Children(func() { ui.Icon(lucide.Plus()).Style(s.FontSize(12)) })
	ColorPopover(add, value, picker)
}

var hueTurn = []ui.GradientStop{
	{Color: s.Hex("#f5222d"), At: 0}, {Color: s.Hex("#fa541c"), At: 1.0 / 12}, {Color: s.Hex("#fa8c16"), At: 2.0 / 12},
	{Color: s.Hex("#faad14"), At: 3.0 / 12}, {Color: s.Hex("#fadb14"), At: 4.0 / 12}, {Color: s.Hex("#a0d911"), At: 5.0 / 12},
	{Color: s.Hex("#52c41a"), At: 6.0 / 12}, {Color: s.Hex("#13c2c2"), At: 7.0 / 12}, {Color: s.Hex("#1677ff"), At: 8.0 / 12},
	{Color: s.Hex("#2f54eb"), At: 9.0 / 12}, {Color: s.Hex("#722ed1"), At: 10.0 / 12}, {Color: s.Hex("#eb2f96"), At: 11.0 / 12},
	{Color: s.Hex("#f5222d"), At: 1},
}

func resolveSwatchColor(bg s.Color, tk *theme.Tokens, active bool) s.Color {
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

func checkColor(bg s.Color, tk *theme.Tokens, active bool) s.Color {
	// Resolve symbolic colors (Palette, LightDark) first, including inactive
	// accent dimming, so a LightDark(s.Transparent, ...) branch sees A == 0.
	bg = resolveSwatchColor(bg, tk, active)
	if bg.A == 0 {
		return tk.Text.Alpha(0.33)
	}
	if bg.A < 255 {
		a := float32(bg.A) / 255
		inv := 1 - a
		bg = s.RGB(
			uint8(float32(bg.R)*a+float32(tk.BgLayout.R)*inv+0.5),
			uint8(float32(bg.G)*a+float32(tk.BgLayout.G)*inv+0.5),
			uint8(float32(bg.B)*a+float32(tk.BgLayout.B)*inv+0.5),
		)
	}
	l := (0.2126*float32(bg.R) + 0.7152*float32(bg.G) + 0.0722*float32(bg.B)) / 255
	if l > 0.6 {
		return s.RGB(0, 0, 0).Alpha(0.33)
	}
	return s.RGB(255, 255, 255).Alpha(0.33)
}
