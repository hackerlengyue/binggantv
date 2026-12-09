package choice

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func TestColorSwatchesChoose(t *testing.T) {
	red, blue := s.Hex("#f5222d"), s.Hex("#1677ff")
	v := ui.NewSignal(red)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			ColorSwatches(v, ColorSwatchesProps{Colors: []ColorSwatch{{Color: red, Title: "Red"}, {Color: blue, Title: "Blue"}}})
		})
	}, 300, 100)
	info, ok := tt.AccessByRole(ui.RoleRadio, "Blue")
	if !ok {
		t.Fatal("no Blue swatch")
	}
	b := info.Bounds
	if b.W != 24 || b.H != 24 {
		t.Errorf("swatch %vx%v, want 24", b.W, b.H)
	}
	if got := testkit.PixelAt(tt, 300, b.X+5, b.Y+12); !testkit.Near(got, blue) {
		t.Errorf("blue swatch %+v", got)
	}
	tt.ClickAt(ui.Point{X: b.X + 12, Y: b.Y + 12})
	tt.Advance(time.Second)
	tt.Frame()
	if v.Get() != blue {
		t.Errorf("value %+v after clicking Blue", v.Get())
	}
	if info, _ := tt.AccessByRole(ui.RoleRadio, "Blue"); !info.Checked {
		t.Error("Blue not checked")
	}
}

func TestColorSwatchesCheckIsCentered(t *testing.T) {
	blue := s.Hex("#1677ff")
	v := ui.NewSignal(blue)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			ColorSwatches(v, ColorSwatchesProps{Colors: []ColorSwatch{{Color: blue, Title: "Blue"}}, Size: 32})
		})
	}, 300, 100)
	info, _ := tt.AccessByRole(ui.RoleRadio, "Blue")
	b := info.Bounds
	ink := func(x0, y0, x1, y1 float32) int {
		n := 0
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				if !testkit.Near(testkit.PixelAt(tt, 300, b.X+x, b.Y+y), blue) {
					n++
				}
			}
		}
		return n
	}
	if n := ink(8, 8, 13, 13); n != 0 {
		t.Errorf("%d check pixels in the top-left corner of the swatch, want the check centered", n)
	}
	if n := ink(10, 10, 22, 22); n == 0 {
		t.Error("no check in the middle of the chosen swatch")
	}
}

func swatchLuminance(c s.Color) float32 {
	return (0.2126*float32(c.R) + 0.7152*float32(c.G) + 0.0722*float32(c.B)) / 255
}

// TestColorSwatchesCheckResolvesSymbolicColors checks that the check of a swatch named symbolically
// (Palette, LightDark), whose own color fields are zero until the theme resolves them, stands out from
// the swatch and follows the theme when it flips.
func TestColorSwatchesCheckResolvesSymbolicColors(t *testing.T) {
	light, dark := theme.Light(), theme.Dark()
	for _, tc := range []struct {
		name    string
		color   s.Color
		lightBG s.Color
		darkBG  s.Color
	}{
		{"Palette", s.Palette.Background, light.BgLayout, dark.BgLayout},
		{"LightDark", s.LightDark(s.Hex("#1f1f1f"), s.Hex("#f0f0f0")), s.Hex("#1f1f1f"), s.Hex("#f0f0f0")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := ui.NewSignal(tc.color)
			tt := testkit.NewTester(t, func() {
				theme.Apply()
				ui.Column().Style(s.Padding(20)).Children(func() {
					ColorSwatches(value, ColorSwatchesProps{
						Colors: []ColorSwatch{{Color: tc.color, Title: "Symbolic"}},
						Size:   32,
					})
				})
			}, 300, 100)
			check := func(isDark bool) {
				t.Helper()
				bg := tc.lightBG
				if isDark {
					bg = tc.darkBG
				}
				info, ok := tt.AccessByRole(ui.RoleRadio, "Symbolic")
				if !ok {
					t.Fatal("no Symbolic swatch")
				}
				b := info.Bounds
				// A point left of the check, inside the circle.
				if got := testkit.PixelAt(tt, 300, b.X+6, b.Y+b.H/2); !testkit.Near(got, bg) {
					t.Errorf("dark=%v swatch fill %+v, want the resolved color %+v", isDark, got, bg)
				}
				// The middle of the swatch holds the check, away from the ring and the corners.
				middle := ui.Rect{X: b.X + b.W/4, Y: b.Y + b.H/4, W: b.W / 2, H: b.H / 2}
				ink := testkit.Ink(tt, 300, middle, bg)
				if swatchLuminance(bg) > 0.5 {
					if swatchLuminance(ink) > swatchLuminance(bg)-0.2 {
						t.Errorf("dark=%v check ink %+v over light color %+v, want darker ink", isDark, ink, bg)
					}
				} else if swatchLuminance(ink) < swatchLuminance(bg)+0.2 {
					t.Errorf("dark=%v check ink %+v over dark color %+v, want lighter ink", isDark, ink, bg)
				}
			}
			check(false)
			for _, isDark := range []bool{true, false} {
				tt.SetDark(isDark)
				tt.Advance(time.Second)
				tt.Frame()
				check(isDark)
			}
		})
	}
}

func TestColorSwatchesTransparentSymbolicAndInactiveAccent(t *testing.T) {
	t.Run("transparent_symbolic_lightdark_shows_checkerboard_and_dark_check", func(t *testing.T) {
		sw := s.LightDark(s.Transparent, s.Hex("#eeeeee"))
		val := ui.NewSignal(sw)
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			ui.Column().Style(s.Padding(10)).Children(func() {
				ColorSwatches(val, ColorSwatchesProps{
					Size: 32,
					Colors: []ColorSwatch{
						{Color: sw, Title: "TransSym"},
					},
				})
			})
		}, 300, 100)

		info, ok := tt.AccessByRole(ui.RoleRadio, "TransSym")
		if !ok {
			t.Fatal("no TransSym swatch")
		}
		b := info.Bounds

		// Light mode: resolved alpha == 0 -> must draw checkerboard (distinct cell pixels) and dark check.
		topLeft := testkit.PixelAt(tt, 300, b.X+6, b.Y+6)
		topRight := testkit.PixelAt(tt, 300, b.X+b.W-6, b.Y+6)
		if topLeft == topRight {
			t.Fatalf("light transparent symbolic swatch missing checkerboard: topLeft=%+v topRight=%+v", topLeft, topRight)
		}
		middle := ui.Rect{X: b.X + b.W/4, Y: b.Y + b.H/4, W: b.W / 2, H: b.H / 2}
		bgLight := theme.Light().BgContainer
		inkLight := testkit.Ink(tt, 300, middle, bgLight)
		if swatchLuminance(inkLight) > swatchLuminance(bgLight)-0.15 {
			t.Fatalf("light transparent symbolic check ink=%+v over %+v, want darker check", inkLight, bgLight)
		}

		// Dark mode: resolves to opaque #eeeeee -> no checkerboard (cells equal) and dark check.
		tt.SetDark(true)
		tt.Advance(time.Second)
		tt.Frame()
		wantDark := s.Hex("#eeeeee")
		gotTL := testkit.PixelAt(tt, 300, b.X+6, b.Y+6)
		gotTR := testkit.PixelAt(tt, 300, b.X+b.W-6, b.Y+6)
		if !testkit.Near(gotTL, wantDark) || !testkit.Near(gotTR, wantDark) {
			t.Fatalf("dark opaque symbolic swatch got TL=%+v TR=%+v, want solid %+v", gotTL, gotTR, wantDark)
		}
		inkDark := testkit.Ink(tt, 300, middle, wantDark)
		if swatchLuminance(inkDark) > swatchLuminance(wantDark)-0.15 {
			t.Fatalf("dark opaque symbolic check ink=%+v over %+v, want darker check", inkDark, wantDark)
		}
	})

	t.Run("inactive_window_dimmed_accent", func(t *testing.T) {
		light, dark := *theme.Light(), *theme.Dark()
		light.Primary = s.Hex("#ffffff")
		light.PrimaryForeground = s.Hex("#aaaaaa")
		light.Yellow9 = s.Hex("#ffffff")
		dark.Primary = s.Hex("#000000")
		dark.PrimaryForeground = s.Hex("#777777")
		dark.Yellow9 = s.Hex("#000000")
		cfg := theme.NewConfig(light, dark)

		for _, tc := range []struct {
			name string
			bg   s.Color
		}{
			{"Accent", s.Palette.Accent},
			{"Selection", s.Palette.Selection},
		} {
			t.Run(tc.name, func(t *testing.T) {
				val := ui.NewSignal(tc.bg)
				tt := testkit.NewTester(t, func() {
					cfg.Apply()
					ui.Column().Style(s.Padding(10)).Children(func() {
						ColorSwatches(val, ColorSwatchesProps{
							Size: 32,
							Colors: []ColorSwatch{
								{Color: tc.bg, Title: tc.name},
							},
						})
					})
				}, 300, 100)

				check := func(isDark, active bool) {
					t.Helper()
					info, ok := tt.AccessByRole(ui.RoleRadio, tc.name)
					if !ok {
						t.Fatalf("no %s swatch", tc.name)
					}
					b := info.Bounds
					fill := testkit.PixelAt(tt, 300, b.X+6, b.Y+b.H/2)
					middle := ui.Rect{X: b.X + b.W/4, Y: b.Y + b.H/4, W: b.W / 2, H: b.H / 2}
					ink := testkit.Ink(tt, 300, middle, fill)
					if swatchLuminance(fill) > 0.5 {
						if swatchLuminance(ink) > swatchLuminance(fill)-0.15 {
							t.Fatalf("dark=%v active=%v check ink=%+v over light fill=%+v, want darker check", isDark, active, ink, fill)
						}
					} else if swatchLuminance(ink) < swatchLuminance(fill)+0.15 {
						t.Fatalf("dark=%v active=%v check ink=%+v over dark fill=%+v, want lighter check", isDark, active, ink, fill)
					}
				}

				check(false, true)
				tt.SetWindowActive(false)
				tt.Advance(time.Second)
				tt.Frame()
				check(false, false)

				tt.SetDark(true)
				tt.Advance(time.Second)
				tt.Frame()
				check(true, false)
				tt.SetWindowActive(true)
				tt.Advance(time.Second)
				tt.Frame()
				check(true, true)
			})
		}
	})

	t.Run("inactive_selection_referencing_translucent_accent", func(t *testing.T) {
		light, dark := *theme.Light(), *theme.Dark()
		light.Primary = s.Hex("#000000").Alpha(0.1)
		light.PrimaryForeground = s.Hex("#aaaaaa")
		light.Yellow9 = s.Palette.Accent
		dark.Primary = s.Hex("#ffffff").Alpha(0.1)
		dark.PrimaryForeground = s.Hex("#777777")
		dark.Yellow9 = s.Palette.Accent
		cfg := theme.NewConfig(light, dark)

		val := ui.NewSignal(s.Palette.Selection)
		tt := testkit.NewTester(t, func() {
			cfg.Apply()
			ui.Column().Style(s.Padding(10)).Children(func() {
				ColorSwatches(val, ColorSwatchesProps{
					Size: 32,
					Colors: []ColorSwatch{
						{Color: s.Palette.Selection, Title: "Sel"},
					},
				})
			})
		}, 300, 100)

		check := func(isDark bool) {
			t.Helper()
			info, ok := tt.AccessByRole(ui.RoleRadio, "Sel")
			if !ok {
				t.Fatal("no Sel swatch")
			}
			b := info.Bounds
			fill := testkit.PixelAt(tt, 300, b.X+6, b.Y+b.H/2)
			middle := ui.Rect{X: b.X + b.W/4, Y: b.Y + b.H/4, W: b.W / 2, H: b.H / 2}
			ink := testkit.Ink(tt, 300, middle, fill)
			if swatchLuminance(fill) > 0.5 {
				if swatchLuminance(ink) > swatchLuminance(fill)-0.15 {
					t.Fatalf("dark=%v inactive selection check ink=%+v over light fill=%+v, want darker check", isDark, ink, fill)
				}
			} else if swatchLuminance(ink) < swatchLuminance(fill)+0.15 {
				t.Fatalf("dark=%v inactive selection check ink=%+v over dark fill=%+v, want lighter check", isDark, ink, fill)
			}
		}

		tt.SetWindowActive(false)
		tt.Advance(time.Second)
		tt.Frame()
		check(false)

		tt.SetDark(true)
		tt.Advance(time.Second)
		tt.Frame()
		check(true)
	})
}
