package display

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func avatarTester(t *testing.T, avatar string, p AvatarProps) *ui.Tester {
	t.Helper()
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(10)).Children(func() {
			Avatar(avatar, p).Label("avatar").Role(ui.RoleImage)
		})
	}, 200, 200)
}

func avatarBox(t *testing.T, tt *ui.Tester) ui.Rect {
	t.Helper()
	info, ok := tt.AccessByRole(ui.RoleImage, "avatar")
	if !ok {
		t.Fatal("no avatar")
	}
	return info.Bounds
}

func TestAvatarSizeAndShape(t *testing.T) {
	tk := theme.Light()
	tt := avatarTester(t, "Ada Lovelace", AvatarProps{Fallback: AvatarText})
	if b := avatarBox(t, tt); b.W != 48 || b.H != 48 {
		t.Errorf("default size %vx%v, want 48", b.W, b.H)
	}
	if got := testkit.PixelAt(tt, 200, 10.5, 10.5); !testkit.Near(got, tk.BgLayout) {
		t.Errorf("square corner %+v, want rounded off (radius 8)", got)
	}
	if got := testkit.PixelAt(tt, 200, 10+4, 10+24); !testkit.Near(got, tk.Border) {
		t.Errorf("text avatar fill %+v, want Border %+v", got, tk.Border)
	}
	tt = avatarTester(t, "Ada Lovelace", AvatarProps{Fallback: AvatarText, Size: 32, Shape: AvatarCircle})
	if b := avatarBox(t, tt); b.W != 32 {
		t.Errorf("size 32: %v", b.W)
	}
	if got := testkit.PixelAt(tt, 200, 10+2, 10+2); !testkit.Near(got, tk.BgLayout) {
		t.Errorf("circle near its corner %+v, want background", got)
	}
}

func TestAvatarTextShowsFirstTwoLetters(t *testing.T) {
	tt := avatarTester(t, "ada lovelace", AvatarProps{Fallback: AvatarText})
	if !tt.HasText("AD") {
		t.Errorf("texts %q, want AD", tt.Texts())
	}
	tt = avatarTester(t, "Lobe", AvatarProps{Fallback: AvatarText, Full: true})
	if !tt.HasText("LOBE") {
		t.Errorf("texts %q, want the whole text LOBE", tt.Texts())
	}
}

func TestAvatarMarbleIsStableAndDiffersBySeed(t *testing.T) {
	px := func(name string) s.Color {
		return testkit.PixelAt(avatarTester(t, name, AvatarProps{}), 200, 10+24, 10+24)
	}
	if a, b := px("ada"), px("ada"); a != b {
		t.Errorf("same seed painted %+v and %+v", a, b)
	}
	if a, b := px("ada"), px("grace"); a == b {
		t.Errorf("different seeds painted the same %+v", a)
	}
	if tt := avatarTester(t, "ada", AvatarProps{}); tt.HasText("AD") {
		t.Error("marble avatar shows text")
	}
}

func TestAvatarEmoji(t *testing.T) {
	tt := avatarTester(t, "🦊", AvatarProps{})
	if !tt.HasText("🦊") {
		t.Errorf("texts %q, want the emoji", tt.Texts())
	}
}

func colorLuminance(c s.Color) float32 {
	return (0.2126*float32(c.R) + 0.7152*float32(c.G) + 0.0722*float32(c.B)) / 255
}

// TestAvatarTextContrastResolvesSymbolicBackground checks that the text of a text fallback reads on a
// background named symbolically (Palette, LightDark), whose own color fields are zero until the theme
// resolves them, and follows the theme when it flips.
func TestAvatarTextContrastResolvesSymbolicBackground(t *testing.T) {
	light, dark := theme.Light(), theme.Dark()
	for _, tc := range []struct {
		name    string
		bg      s.Color
		lightBG s.Color
		darkBG  s.Color
	}{
		{"Palette", s.Palette.Background, light.BgLayout, dark.BgLayout},
		{"LightDark", s.LightDark(s.Hex("#1f1f1f"), s.Hex("#f0f0f0")), s.Hex("#1f1f1f"), s.Hex("#f0f0f0")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tt := avatarTester(t, "AB", AvatarProps{Fallback: AvatarText, Background: tc.bg})
			check := func(isDark bool) {
				t.Helper()
				bg := tc.lightBG
				if isDark {
					bg = tc.darkBG
				}
				b := avatarBox(t, tt)
				if got := testkit.PixelAt(tt, 200, b.X+4, b.Y+b.H/2); !testkit.Near(got, bg) {
					t.Errorf("dark=%v avatar fill %+v, want the resolved background %+v", isDark, got, bg)
				}
				// The middle of the avatar holds the text, away from the rounded corners the window shows.
				middle := ui.Rect{X: b.X + b.W/4, Y: b.Y + b.H/4, W: b.W / 2, H: b.H / 2}
				ink := testkit.Ink(tt, 200, middle, bg)
				if colorLuminance(bg) > 0.5 {
					if colorLuminance(ink) > 0.35 {
						t.Errorf("dark=%v text ink %+v over light background %+v, want dark ink", isDark, ink, bg)
					}
				} else if colorLuminance(ink) < 0.65 {
					t.Errorf("dark=%v text ink %+v over dark background %+v, want light ink", isDark, ink, bg)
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

func TestAvatarTextContrastTransparentAndInactiveAccent(t *testing.T) {
	t.Run("transparent_symbolic_uses_layout_backdrop", func(t *testing.T) {
		bg := s.LightDark(s.Hex("#202020"), s.Hex("#ffffff")).Alpha(0)
		tt := avatarTester(t, "AB", AvatarProps{Fallback: AvatarText, Background: bg})
		check := func(isDark bool) {
			t.Helper()
			backdrop := theme.Light().BgLayout
			if isDark {
				backdrop = theme.Dark().BgLayout
			}
			b := avatarBox(t, tt)
			middle := ui.Rect{X: b.X + b.W/4, Y: b.Y + b.H/4, W: b.W / 2, H: b.H / 2}
			ink := testkit.Ink(tt, 200, middle, backdrop)
			if isDark {
				if colorLuminance(ink) < 0.65 {
					t.Fatalf("dark transparent symbolic avatar ink = %+v over %+v, want light ink", ink, backdrop)
				}
			} else if colorLuminance(ink) > 0.35 {
				t.Fatalf("light transparent symbolic avatar ink = %+v over %+v, want dark ink", ink, backdrop)
			}
		}
		check(false)
		tt.SetDark(true)
		tt.Advance(time.Second)
		tt.Frame()
		check(true)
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
				tt := testkit.NewTester(t, func() {
					cfg.Apply()
					ui.Column().Style(s.Padding(10)).Children(func() {
						Avatar("AB", AvatarProps{Fallback: AvatarText, Background: tc.bg}).Label("avatar").Role(ui.RoleImage)
					})
				}, 200, 200)

				check := func(isDark, active bool) {
					t.Helper()
					b := avatarBox(t, tt)
					fill := testkit.PixelAt(tt, 200, b.X+4, b.Y+b.H/2)
					middle := ui.Rect{X: b.X + b.W/4, Y: b.Y + b.H/4, W: b.W / 2, H: b.H / 2}
					ink := testkit.Ink(tt, 200, middle, fill)
					if colorLuminance(fill) > 0.5 {
						if colorLuminance(ink) > 0.35 {
							t.Fatalf("dark=%v active=%v ink=%+v over light fill=%+v, want dark ink", isDark, active, ink, fill)
						}
					} else if colorLuminance(ink) < 0.65 {
						t.Fatalf("dark=%v active=%v ink=%+v over dark fill=%+v, want light ink", isDark, active, ink, fill)
					}
				}

				// Light active (#ffffff -> dark ink), then inactive (dimmed #4d4d4d -> light ink).
				check(false, true)
				tt.SetWindowActive(false)
				tt.Frame()
				check(false, false)

				// Dark inactive (dimmed #c2c2c2 -> dark ink), then dark active (#000000 -> light ink).
				tt.SetDark(true)
				tt.Advance(time.Second)
				tt.Frame()
				check(true, false)
				tt.SetWindowActive(true)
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

		tt := testkit.NewTester(t, func() {
			cfg.Apply()
			ui.Column().Style(s.Padding(10)).Children(func() {
				Avatar("AB", AvatarProps{Fallback: AvatarText, Background: s.Palette.Selection}).Label("avatar").Role(ui.RoleImage)
			})
		}, 200, 200)

		check := func(isDark bool) {
			t.Helper()
			b := avatarBox(t, tt)
			fill := testkit.PixelAt(tt, 200, b.X+4, b.Y+b.H/2)
			middle := ui.Rect{X: b.X + b.W/4, Y: b.Y + b.H/4, W: b.W / 2, H: b.H / 2}
			ink := testkit.Ink(tt, 200, middle, fill)
			if colorLuminance(fill) > 0.5 {
				if colorLuminance(ink) > 0.35 {
					t.Fatalf("dark=%v inactive selection ink=%+v over light fill=%+v, want dark ink", isDark, ink, fill)
				}
			} else if colorLuminance(ink) < 0.65 {
				t.Fatalf("dark=%v inactive selection ink=%+v over dark fill=%+v, want light ink", isDark, ink, fill)
			}
		}

		tt.SetWindowActive(false)
		tt.Frame()
		check(false)

		tt.SetDark(true)
		tt.Advance(time.Second)
		tt.Frame()
		check(true)
	})
}
