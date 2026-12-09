package choice

import (
	"math"
	"strconv"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

const (
	panelWidth = 240
	thumbSize  = 14
)

// pickerState is what a picker's panel keeps between its controls: the color as hue, saturation,
// brightness and alpha, and the color last written to the bound signal, so that the app's own
// writes are told from the panel's.
type pickerState struct {
	hsv    hsva
	last   s.Color
	synced bool
}

// syncPicker follows the bound color when it changed outside the panel, keeping the hue when the
// new color is grey or black, and moves the hue and alpha sliders with it.
func syncPicker(value *ui.Signal[s.Color], st *ui.Signal[pickerState], hue, alpha *ui.Signal[float64]) {
	saved := st.Peek()
	v := value.Peek()
	if saved.synced && v == saved.last {
		return
	}
	next := toHSV(v)
	if saved.synced && (next.s == 0 || next.v == 0) {
		next.h = saved.hsv.h
	}
	saved.hsv, saved.last, saved.synced = next, v, true
	st.Set(saved)
	hue.Set(float64(next.h))
	alpha.Set(float64(next.a))
}

// pickTo writes the panel's color to the bound signal and remembers it as the panel's own write.
func pickTo(value *ui.Signal[s.Color], st *ui.Signal[pickerState], h hsva) {
	col := h.color()
	saved := st.Peek()
	saved.hsv, saved.last, saved.synced = h, col, true
	st.Set(saved)
	value.Set(col)
}

var rainbow = []ui.GradientStop{
	{Color: s.RGB(255, 0, 0), At: 0}, {Color: s.RGB(255, 255, 0), At: 1.0 / 6}, {Color: s.RGB(0, 255, 0), At: 2.0 / 6},
	{Color: s.RGB(0, 255, 255), At: 3.0 / 6}, {Color: s.RGB(0, 0, 255), At: 4.0 / 6}, {Color: s.RGB(255, 0, 255), At: 5.0 / 6},
	{Color: s.RGB(255, 0, 0), At: 1},
}

// colorPanel fills panel with the picker's controls for *value, opening by open: a saturation and
// brightness area, a hue slider, an optional alpha slider, a compare tile, hex and alpha fields
// and presets.
func colorPanel(open *ui.Signal[bool], value *ui.Signal[s.Color], p ColorPickerProps, panel ui.Element) {
	v0 := value.Peek()
	h0 := toHSV(v0)
	st := ui.NewSignal(pickerState{hsv: h0, last: v0, synced: true})
	hue := ui.NewSignal(float64(h0.h))
	alpha := ui.NewSignal(float64(h0.a))
	original := ui.NewSignal(v0)

	ui.Watch(open.Get, func(isOpen, _ bool) {
		if isOpen {
			original.Set(value.Peek())
			syncPicker(value, st, hue, alpha)
		}
	})
	ui.Watch(value.Get, func(_, _ s.Color) { syncPicker(value, st, hue, alpha) })
	ui.Watch(hue.Get, func(h, _ float64) {
		saved := st.Peek()
		if float64(saved.hsv.h) == h {
			return
		}
		next := saved.hsv
		next.h = float32(h)
		pickTo(value, st, next)
	})
	ui.Watch(alpha.Get, func(a, _ float64) {
		saved := st.Peek()
		if float64(saved.hsv.a) == a {
			return
		}
		next := saved.hsv
		next.a = float32(a)
		pickTo(value, st, next)
	})

	panel.Children(func() {
		ui.Column().Style(s.Width(panelWidth), s.Gap(12)).Children(func() {
			saturationArea(value, st)
			ui.Row().Style(s.Gap(10), s.Align(s.Center)).Children(func() {
				ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(10)).Children(func() {
					opaque := func() hsva {
						h := st.Get().hsv
						h.a = 1
						return h
					}
					pickerSlider(l10n.Bind("colorHue"), hue, 0, 360, func() s.Color {
						h := opaque()
						h.s, h.v = 1, 1
						return h.color()
					}, func(track ui.Element) {
						track.Style(ui.GradientFill(ui.LinearGradient{Angle: 90, Stops: rainbow}))
					})
					if p.Alpha {
						pickerSlider(l10n.Bind("colorAlpha"), alpha, 0, 1, func() s.Color {
							return value.Get()
						}, func(track ui.Element) {
							track.Children(func() {
								checkerboard(4)
								ui.Box().Style(
									s.Position(s.Absolute),
									s.Left(0), s.Top(0), s.Right(0), s.Bottom(0),
									s.Dynamic(func() s.Attr {
										o := opaque().color()
										return ui.GradientFill(ui.LinearGradient{Angle: 90, Stops: []ui.GradientStop{
											{Color: o.Alpha(0), At: 0},
											{Color: o, At: 1},
										}})
									}),
								).IgnoreInput(true)
							})
						})
					}
				})
				compare(value, original, p.Alpha)
			})
			colorInputs(value, st, alpha, p.Alpha)
			if len(p.Presets) > 0 {
				presets(value, p.Presets)
			}
		})
	})
}

func saturationArea(value *ui.Signal[s.Color], st *ui.Signal[pickerState]) {
	area := ui.ButtonBase()
	area.Label(l10n.Bind("colorSaturation"))
	area.Role(ui.RoleSlider)
	area.Style(
		s.Width(panelWidth),
		s.Height(150),
		s.Radius(10),
		s.Cursor(s.CursorCrosshair),
		s.Dynamic(func() s.Attr {
			h := st.Get().hsv
			h.s, h.v, h.a = 1, 1, 1
			return s.Background(h.color())
		}),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Shadow(s.BoxShadow{Spread: 1, Color: tk.FillSecondary, Inset: true})
		}),
	)

	pickAt := func(x, y float32) {
		h := st.Peek().hsv
		h.s, h.v = clamp01(x/panelWidth), 1-clamp01(y/150)
		pickTo(value, st, h)
	}
	dragging := false
	area.OnPointer(func(ev ui.PointerEvent) {
		switch ev.Kind {
		case ui.PointerPress:
			if ev.Button != 0 {
				return
			}
			dragging = true
			pickAt(ev.X, ev.Y)
		case ui.PointerMove:
			if !dragging || ev.Button != 0 {
				return
			}
			pickAt(ev.X, ev.Y)
		case ui.PointerRelease, ui.PointerCancel:
			dragging = false
		}
	})
	for _, k := range []struct {
		key    ui.Key
		ds, dv float32
	}{
		{ui.KeyLeft, -0.01, 0}, {ui.KeyRight, 0.01, 0}, {ui.KeyUp, 0, 0.01}, {ui.KeyDown, 0, -0.01},
	} {
		k := k
		area.OnShortcut(0, k.key, func() {
			h := st.Peek().hsv
			h.s, h.v = clamp01(h.s+k.ds), clamp01(h.v+k.dv)
			pickTo(value, st, h)
		})
	}

	area.Children(func() {
		ui.Box().Style(
			s.Position(s.Absolute),
			s.Left(0), s.Top(0), s.Right(0), s.Bottom(0),
			s.Radius(10),
			ui.GradientFill(ui.LinearGradient{Angle: 90, Stops: []ui.GradientStop{
				{Color: s.RGB(255, 255, 255), At: 0}, {Color: s.RGBA(255, 255, 255, 0), At: 1},
			}}),
		).IgnoreInput(true)
		ui.Box().Style(
			s.Position(s.Absolute),
			s.Left(0), s.Top(0), s.Right(0), s.Bottom(0),
			s.Radius(10),
			ui.GradientFill(ui.LinearGradient{Angle: 180, Stops: []ui.GradientStop{
				{Color: s.RGBA(0, 0, 0, 0), At: 0}, {Color: s.RGB(0, 0, 0), At: 1},
			}}),
		).IgnoreInput(true)
		pickerThumb(func() s.Color {
			h := st.Get().hsv
			h.a = 1
			return h.color()
		}).Style(
			s.Left(func() float32 { return st.Get().hsv.s*panelWidth - thumbSize/2 }),
			s.Top(func() float32 { return (1-st.Get().hsv.v)*150 - thumbSize/2 }),
		)
	})
}

// pickerThumb is the round handle of the saturation area and of the color sliders, filled with
// fill as it follows what it reads.
func pickerThumb(fill func() s.Color) ui.Element {
	return ui.Box().Style(
		s.Position(s.Absolute),
		s.Width(thumbSize),
		s.Height(thumbSize),
		s.Radius(thumbSize/2),
		s.BorderWidth(2),
		s.BorderColor(s.RGB(255, 255, 255)),
		s.Background(fill),
		s.Shadow(
			s.BoxShadow{Spread: 1, Color: s.RGBA(0, 0, 0, 0.18)},
			s.BoxShadow{Y: 1, Blur: 4, Color: s.RGBA(0, 0, 0, 0.3)},
		),
	).IgnoreInput(true)
}

// pickerSlider is a color slider along its track from lo to hi: a thick rounded track the caller
// decorates, and a thumb filled with fill.
func pickerSlider(label func() string, v *ui.Signal[float64], lo, hi float64, fill func() s.Color, decorate func(track ui.Element)) {
	sl := ui.SliderBase(v, lo, hi)
	sl.Label(label)
	sl.Style(
		s.Height(thumbSize),
		s.Width(s.Fill),
		s.PaddingX(thumbSize/2),
		s.Cursor(s.CursorPointer),
	).FocusRing(false)
	frac := func() float32 {
		return float32(clamp01(float32((v.Get() - lo) / (hi - lo))))
	}
	sl.Children(func() {
		track := ui.Box().Style(
			s.Position(s.Absolute),
			s.Left(0), s.Right(0), s.Top(2),
			s.Height(10),
			s.Radius(5),
			s.Overflow(s.Clip),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Shadow(s.BoxShadow{Spread: 1, Color: tk.FillSecondary, Inset: true})
			}),
		).IgnoreInput(true)
		decorate(track)
		thumb := pickerThumb(fill).Style(
			s.Top(0),
			s.Left(func() float32 { return frac() * (sl.Size().Get().Width - thumbSize) }),
		)
		thumb.Draw(func(pt *ui.Painter, r ui.Rect) {
			if sl.FocusVisible() {
				pt.FocusRing(r, thumbSize/2)
			}
		})
		ui.Effect(func() {
			sl.FocusVisible()
			thumb.Repaint()
		})
	})
}

// checkerboard adds a box filling its parent with the cells of a transparent color's backdrop,
// each cell DIPs wide.
func checkerboard(cell float32) ui.Element {
	tokens := theme.TokensReader()
	box := ui.Box().Style(
		s.Position(s.Absolute),
		s.Left(0), s.Top(0), s.Right(0), s.Bottom(0),
	).IgnoreInput(true)
	box.Draw(func(pt *ui.Painter, r ui.Rect) {
		color := tokens.Peek().FillSecondary
		for y := float32(0); y < r.H; y += cell {
			for x := float32(0); x < r.W; x += cell {
				if int(x/cell+y/cell)%2 == 0 {
					pt.Fill(ui.Rect{X: r.X + x, Y: r.Y + y, W: min(cell, r.W-x), H: min(cell, r.H-y)}, color, 0)
				}
			}
		}
	})
	ui.Effect(func() {
		_ = tokens.Get()
		box.Repaint()
	})
	return box
}

func compare(value, original *ui.Signal[s.Color], alpha bool) {
	h := float32(28)
	if alpha {
		h = 30
	}
	col := ui.Column().Style(
		s.Width(28),
		s.Height(h),
		s.Radius(8),
		s.Overflow(s.Clip),
		s.NoShrink(true),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Shadow(s.BoxShadow{Spread: 1, Color: tk.FillSecondary, Inset: true})
		}),
	)
	col.Children(func() {
		checkerboard(4)
		restore := ui.ButtonBase()
		restore.Label(l10n.Bind("colorRestore"))
		restore.Style(
			s.Position(s.Absolute),
			s.Left(0), s.Top(0), s.Right(0),
			s.Height(h/2),
			s.Cursor(s.CursorPointer),
			s.Background(func() s.Color { return original.Get() }),
		)
		restore.OnClick(func() { value.Set(original.Peek()) })
		ui.Box().Style(
			s.Position(s.Absolute),
			s.Left(0), s.Top(h/2), s.Right(0),
			s.Height(h/2),
			s.Background(func() s.Color { return value.Get() }),
		)
	})
}

func colorInputs(value *ui.Signal[s.Color], st *ui.Signal[pickerState], alpha *ui.Signal[float64], hasAlpha bool) {
	hex := ui.NewSignal(formatHex(value.Peek()))
	hexDirty := false
	var hexIn *ui.TextInputElement
	commitHex := func() {
		if !hexDirty {
			hex.Set(formatHex(value.Peek()))
			return
		}
		hexDirty = false
		text := hex.Peek()
		if col, ok := parseHex(text); ok {
			if len(strings.TrimPrefix(strings.TrimSpace(text), "#")) <= 6 && hasAlpha {
				col.A = value.Peek().A
			}
			value.Set(col)
		}
		hex.Set(formatHex(value.Peek()))
	}

	alphaText := ui.NewSignal(strconv.Itoa(int(float32(value.Peek().A)/255*100 + 0.5)))
	alphaDirty := false
	var alphaIn *ui.TextInputElement
	commitAlpha := func() {
		if !alphaDirty {
			alphaText.Set(strconv.Itoa(int(float32(value.Peek().A)/255*100 + 0.5)))
			return
		}
		alphaDirty = false
		if n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(alphaText.Peek()), "%")); err == nil {
			h := st.Peek().hsv
			h.a = clamp01(float32(n) / 100)
			pickTo(value, st, h)
			alpha.Set(float64(h.a))
		}
		alphaText.Set(strconv.Itoa(int(float32(value.Peek().A)/255*100 + 0.5)))
	}

	// Commit pending edits if the popover dismisses and unmounts before blur runs.
	ui.OnCleanup(func() {
		if hexDirty {
			commitHex()
		}
		if alphaDirty {
			commitAlpha()
		}
	})

	ui.Row().Style(s.Gap(6), s.Align(s.Center)).Children(func() {
		ui.Column().Style(s.Grow(1), s.MinWidth(0)).Children(func() {
			hexIn = field.Input(hex, field.InputProps{Size: theme.Small})
			hexIn.Label("Hex")
			hexIn.OnChange(func() { hexDirty = true })
			hexIn.OnSubmit(commitHex)
			hexIn.OnFocus(func(focused bool) {
				if !focused {
					commitHex()
				}
			})
			hexIn.Style(s.FontFeatures("tnum"))
		})
		if !hasAlpha {
			return
		}
		ui.Box().Style(s.Width(52), s.NoShrink(true)).Children(func() {
			alphaIn = field.Input(alphaText, field.InputProps{Size: theme.Small})
			alphaIn.Label(l10n.Bind("colorAlphaPercent"))
			alphaIn.OnChange(func() { alphaDirty = true })
			alphaIn.OnSubmit(commitAlpha)
			alphaIn.OnFocus(func(focused bool) {
				if !focused {
					commitAlpha()
				}
			})
			alphaIn.Style(s.FontFeatures("tnum"))
		})
	})

	ui.Watch(value.Get, func(v, _ s.Color) {
		if !hexDirty {
			hex.Set(formatHex(v))
		}
		if !alphaDirty {
			alphaText.Set(strconv.Itoa(int(float32(v.A)/255*100 + 0.5)))
		}
	})
}

func presets(value *ui.Signal[s.Color], colors []s.Color) {
	ui.Column().Style(s.Gap(8)).Children(func() {
		ui.Box().Style(
			s.Height(1),
			s.Width(s.Fill),
			s.Margin(0, 0, 4, 0),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BorderSecondary) }),
		)
		ui.Text(l10n.Bind("colorPresets")).Style(
			s.FontSize(11),
			s.FontWeight(500),
			s.Padding(0, 2),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
		)
		cell := float32(math.Floor((panelWidth-8*5)/9*100)) / 100
		ui.Row().Style(s.Wrap(true), s.Gap(5)).Children(func() {
			for i, col := range colors {
				b := ui.ButtonBase()
				b.Key(i)
				b.Label(formatHex(col))
				b.Style(
					s.Width(cell),
					s.Height(cell),
					s.Radius(6),
					s.Overflow(s.Clip),
					s.Cursor(s.CursorPointer),
					s.Background(col),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						inset := s.BoxShadow{Spread: 1, Color: tk.FillSecondary, Inset: true}
						if value.Get() == col {
							return s.Shadow(inset,
								s.BoxShadow{Spread: 2, Color: tk.BgElevated},
								s.BoxShadow{Spread: 3.5, Color: tk.Text},
							)
						}
						return s.Shadow(inset)
					}),
				)
				b.OnClick(func() { value.Set(col) })
			}
		})
	})
}

func clamp01(v float32) float32 { return min(max(v, 0), 1) }
