package theme_test

import (
	"runtime"
	"testing"
	"time"
	"weak"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/lobehub/lobe-mygo/pkg/theme"
)

// scopeConfig makes a Config whose light and dark layouts differ from every
// other in native theme fields, so a dimmed inactive-window copy of it can be
// told apart in TokensFor.
func scopeConfig(lightBg, darkBg s.Color) *theme.Config {
	light, dark := *theme.Light(), *theme.Dark()
	light.BgLayout, dark.BgLayout = lightBg, darkBg
	return theme.NewConfig(light, dark)
}

func bgOf(cfg *theme.Config, dark bool) s.Color {
	return cfg.Tokens(dark).BgLayout
}

func pixelAt(tt *ui.Tester, width float32, x, y float32) s.Color {
	img := tt.Image()
	scale := float32(img.Bounds().Dx()) / width
	p := img.RGBAAt(int(x*scale), int(y*scale))
	return s.RGBA(p.R, p.G, p.B, float32(p.A)/255)
}

func bgRule(tk *theme.Tokens) s.Attr { return s.Background(tk.BgLayout) }

func box40(rule theme.StyleRule) {
	ui.Box().Style(s.Width(40), s.Height(40), theme.Style(rule))
}

func TestStyleScopeFollowsSource(t *testing.T) {
	t.Run("static scope stays pinned across a window flip", func(t *testing.T) {
		window := scopeConfig(s.RGB(0, 0, 0), s.RGB(0, 0, 1))
		scoped := scopeConfig(s.RGB(200, 20, 20), s.RGB(20, 20, 200))
		deferred := ui.NewSignal(false)
		tt := ui.NewTester(func() {
			window.Apply()
			theme.Scope(scoped.Theme(false)).Children(func() {
				ui.Show(deferred, func() { box40(bgRule) })
			})
		}, 80, 80)
		// A branch mounted after the scope's body resolves the scope too.
		deferred.Set(true)
		tt.Frame()
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(scoped, false) {
			t.Fatalf("scope pixel = %+v, want %+v", got, bgOf(scoped, false))
		}
		tt.SetDark(true)
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(scoped, false) {
			t.Fatalf("pixel after window dark = %+v, want the scope's light %+v", got, bgOf(scoped, false))
		}
	})

	t.Run("dynamic scope switches brands independently of the window", func(t *testing.T) {
		picked := ui.NewSignal(false)
		a := scopeConfig(s.RGB(10, 200, 10), s.RGB(10, 220, 10))
		b := scopeConfig(s.RGB(20, 20, 200), s.RGB(20, 20, 220))
		source := func() *ui.Theme {
			if picked.Get() {
				return b.Theme(true)
			}
			return a.Theme(false)
		}
		tt := ui.NewTester(func() {
			theme.Apply()
			theme.Scope(source).Children(func() { box40(bgRule) })
		}, 80, 80)
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(a, false) {
			t.Fatalf("pixel = %+v, want brand A light %+v", got, bgOf(a, false))
		}
		picked.Set(true)
		tt.Frame()
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(b, true) {
			t.Fatalf("pixel after switch = %+v, want brand B dark %+v", got, bgOf(b, true))
		}
		// The window's own appearance must not move the scope.
		tt.SetDark(true)
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(b, true) {
			t.Fatalf("pixel after window dark = %+v, want brand B dark %+v", got, bgOf(b, true))
		}
		picked.Set(false)
		tt.Frame()
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(a, false) {
			t.Fatalf("pixel after switching back = %+v, want brand A light %+v", got, bgOf(a, false))
		}
	})

	t.Run("dynamic scope follows the window appearance", func(t *testing.T) {
		cfg := scopeConfig(s.RGB(30, 40, 50), s.RGB(60, 70, 80))
		tt := ui.NewTester(func() {
			c := ui.Current()
			cfg.Apply()
			theme.Scope(func() *ui.Theme { return c.Theme() }).Children(func() { box40(bgRule) })
		}, 80, 80)
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(cfg, false) {
			t.Fatalf("pixel = %+v, want light %+v", got, bgOf(cfg, false))
		}
		tt.SetDark(true)
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(cfg, true) {
			t.Fatalf("pixel after dark = %+v, want dark %+v", got, bgOf(cfg, true))
		}
	})

	t.Run("a reader source follows its signal", func(t *testing.T) {
		a := scopeConfig(s.RGB(120, 30, 30), s.RGB(30, 120, 30))
		b := scopeConfig(s.RGB(30, 30, 120), s.RGB(120, 120, 30))
		sig := ui.NewSignal(a.Theme(false))
		tt := ui.NewTester(func() {
			theme.Apply()
			theme.ScopeReader(sig).Children(func() { box40(bgRule) })
		}, 80, 80)
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(a, false) {
			t.Fatalf("pixel = %+v, want brand A light %+v", got, bgOf(a, false))
		}
		sig.Set(b.Theme(true))
		tt.Frame()
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(b, true) {
			t.Fatalf("pixel after signal change = %+v, want brand B dark %+v", got, bgOf(b, true))
		}
	})

	t.Run("a branch mounted by the same change sees the new theme", func(t *testing.T) {
		picked := ui.NewSignal(false)
		a := scopeConfig(s.RGB(15, 150, 15), s.RGB(25, 150, 25))
		b := scopeConfig(s.RGB(150, 15, 150), s.RGB(150, 25, 150))
		tt := ui.NewTester(func() {
			theme.Apply()
			theme.Scope(func() *ui.Theme {
				if picked.Get() {
					return b.Theme(true)
				}
				return a.Theme(false)
			}).Children(func() {
				// The branch mounts in the flush that flips the scope's
				// theme: whichever runs first, it draws in the new one.
				ui.Show(func() bool { return picked.Get() }, func() { box40(bgRule) })
			})
		}, 80, 80)
		if got := pixelAt(tt, 80, 10, 10); got != theme.Light().BgLayout {
			t.Fatalf("pixel = %+v, want the empty window's background", got)
		}
		picked.Set(true)
		tt.Frame()
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(b, true) {
			t.Fatalf("branch pixel = %+v, want brand B dark %+v", got, bgOf(b, true))
		}
	})

	t.Run("a memo source follows as it recomputes", func(t *testing.T) {
		picked := ui.NewSignal(false)
		a := scopeConfig(s.RGB(80, 10, 10), s.RGB(10, 80, 10))
		b := scopeConfig(s.RGB(10, 10, 80), s.RGB(80, 80, 10))
		tt := ui.NewTester(func() {
			theme.Apply()
			src := ui.NewMemo(func() *ui.Theme {
				if picked.Get() {
					return b.Theme(true)
				}
				return a.Theme(false)
			})
			theme.Scope(src).Children(func() { box40(bgRule) })
		}, 80, 80)
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(a, false) {
			t.Fatalf("pixel = %+v, want brand A light %+v", got, bgOf(a, false))
		}
		picked.Set(true)
		tt.Frame()
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(b, true) {
			t.Fatalf("pixel after memo change = %+v, want brand B dark %+v", got, bgOf(b, true))
		}
	})

	t.Run("nested scope inherits the outer scope live", func(t *testing.T) {
		picked := ui.NewSignal(false)
		outerA := scopeConfig(s.RGB(90, 10, 10), s.RGB(10, 90, 10))
		outerB := scopeConfig(s.RGB(10, 10, 90), s.RGB(90, 90, 10))
		tt := ui.NewTester(func() {
			theme.Apply()
			theme.Scope(func() *ui.Theme {
				if picked.Get() {
					return outerB.Theme(true)
				}
				return outerA.Theme(false)
			}).Children(func() {
				theme.Inherit().Children(func() { box40(bgRule) })
			})
		}, 80, 80)
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(outerA, false) {
			t.Fatalf("pixel = %+v, want outer A light %+v", got, bgOf(outerA, false))
		}
		picked.Set(true)
		tt.Frame()
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(outerB, true) {
			t.Fatalf("pixel after outer switch = %+v, want outer B dark %+v", got, bgOf(outerB, true))
		}
	})

	t.Run("a nested scope of its own keeps its theme", func(t *testing.T) {
		picked := ui.NewSignal(false)
		outerA := scopeConfig(s.RGB(5, 90, 5), s.RGB(6, 90, 6))
		outerB := scopeConfig(s.RGB(5, 5, 90), s.RGB(6, 6, 90))
		inner := scopeConfig(s.RGB(230, 30, 30), s.RGB(30, 230, 30))
		tt := ui.NewTester(func() {
			theme.Apply()
			theme.Scope(func() *ui.Theme {
				if picked.Get() {
					return outerB.Theme(true)
				}
				return outerA.Theme(false)
			}).Children(func() {
				theme.Scope(inner.Theme(false)).Children(func() { box40(bgRule) })
			})
		}, 80, 80)
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(inner, false) {
			t.Fatalf("pixel = %+v, want inner %+v", got, bgOf(inner, false))
		}
		picked.Set(true)
		tt.Frame()
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(inner, false) {
			t.Fatalf("pixel after outer switch = %+v, want inner still %+v", got, bgOf(inner, false))
		}
	})

	t.Run("a static scope on the window's own theme stays pinned", func(t *testing.T) {
		cfg := scopeConfig(s.RGB(200, 30, 30), s.RGB(30, 30, 200))
		var ctx *ui.Context
		tt := ui.NewTester(func() {
			ctx = ui.Current()
			ctx.SetTheme(cfg.Theme(false))
			theme.Scope(cfg.Theme(false)).Children(func() { box40(bgRule) })
		}, 80, 80)
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(cfg, false) {
			t.Fatalf("pixel = %+v, want the scope's light %+v", got, bgOf(cfg, false))
		}
		ctx.SetTheme(cfg.Theme(true))
		tt.Frame()
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(cfg, false) {
			t.Fatalf("pixel after the window's own flip = %+v, want the scope's light %+v", got, bgOf(cfg, false))
		}
	})

	t.Run("deferred mounts follow the scope", func(t *testing.T) {
		picked := ui.NewSignal(false)
		open := ui.NewSignal(false)
		items := ui.NewSignalFunc([]int{0, 1}, nil)
		a := scopeConfig(s.RGB(40, 200, 40), s.RGB(40, 220, 40))
		b := scopeConfig(s.RGB(40, 40, 200), s.RGB(40, 40, 220))
		source := func() *ui.Theme {
			if picked.Get() {
				return b.Theme(true)
			}
			return a.Theme(false)
		}
		var forTokens []*theme.Tokens
		tt := ui.NewTester(func() {
			theme.Apply()
			theme.Scope(source).Children(func() {
				ui.Show(open, func() { box40(bgRule) })
				ui.For(items, func(i int) int { return i }, func(int) {
					ui.Box().Style(s.Width(10), s.Height(10), theme.Style(func(tk *theme.Tokens) s.Attr {
						forTokens = append(forTokens, tk)
						return s.Background(tk.BgLayout)
					}))
				})
			})
		}, 80, 80)
		// The rows were made with the scope's tokens, though after the
		// scope's own element.
		if len(forTokens) != 2 || *forTokens[0] != *a.Tokens(false) {
			t.Fatalf("row tokens = %d, want two rows with brand A's tokens", len(forTokens))
		}
		open.Set(true)
		tt.Frame()
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(a, false) {
			t.Fatalf("shown branch pixel = %+v, want brand A light %+v", got, bgOf(a, false))
		}
		picked.Set(true)
		tt.Frame()
		if got := pixelAt(tt, 80, 10, 10); got != bgOf(b, true) {
			t.Fatalf("shown branch pixel after switch = %+v, want brand B dark %+v", got, bgOf(b, true))
		}
		forTokens = nil
		items.Set([]int{0, 1, 2})
		tt.Frame()
		// New rows are made after the switch and in the live scope.
		if len(forTokens) == 0 {
			t.Fatal("rows made after the switch recorded no tokens")
		}
		for _, tk := range forTokens {
			if *tk != *b.Tokens(true) {
				t.Fatalf("new row tokens = Dark %v BgLayout %+v, want brand B's dark", tk.Dark, tk.BgLayout)
			}
		}
	})

	t.Run("grid view cells resolve the scope", func(t *testing.T) {
		picked := ui.NewSignal(false)
		items := ui.NewSignalFunc([]int{0, 1}, nil)
		a := scopeConfig(s.RGB(70, 200, 70), s.RGB(70, 220, 70))
		b := scopeConfig(s.RGB(70, 70, 200), s.RGB(70, 70, 220))
		var cellTokens []*theme.Tokens
		tt := ui.NewTester(func() {
			theme.Apply()
			theme.Scope(func() *ui.Theme {
				if picked.Get() {
					return b.Theme(true)
				}
				return a.Theme(false)
			}).Children(func() {
				ui.GridView(items, func(i int) int { return i }, func(int, ui.ListRow) {
					ui.Box().Style(s.Width(s.Fill), s.Height(s.Fill), theme.Style(func(tk *theme.Tokens) s.Attr {
						cellTokens = append(cellTokens, tk)
						return s.Background(tk.BgLayout)
					}))
				})
			})
		}, 160, 160)
		if len(cellTokens) == 0 || *cellTokens[0] != *a.Tokens(false) {
			t.Fatalf("cell tokens = %d, want cells made in brand A's light tokens", len(cellTokens))
		}
		picked.Set(true)
		tt.Frame()
		last := cellTokens[len(cellTokens)-1]
		if *last != *b.Tokens(true) {
			t.Fatalf("cell tokens after switch = Dark %v BgLayout %+v, want brand B's dark", last.Dark, last.BgLayout)
		}
	})

	t.Run("overlay panels resolve the scope", func(t *testing.T) {
		picked := ui.NewSignal(false)
		a := scopeConfig(s.RGB(60, 160, 60), s.RGB(60, 180, 60))
		b := scopeConfig(s.RGB(160, 60, 160), s.RGB(180, 60, 180))
		var panelTokens []*theme.Tokens
		anchor := ui.NewSignal(false)
		tt := ui.NewTester(func() {
			theme.Apply()
			theme.Scope(func() *ui.Theme {
				if picked.Get() {
					return b.Theme(true)
				}
				return a.Theme(false)
			}).Children(func() {
				btn := ui.ButtonBase().Label("anchor")
				ui.Popover(btn, anchor, func(panel ui.Element) {
					panel.Style(s.Width(30), s.Height(30), theme.Style(func(tk *theme.Tokens) s.Attr {
						panelTokens = append(panelTokens, tk)
						return s.Background(tk.BgLayout)
					}))
				})
			})
		}, 160, 160)
		anchor.Set(true)
		tt.Frame()
		if len(panelTokens) == 0 || *panelTokens[0] != *a.Tokens(false) {
			t.Fatalf("panel tokens = %d, want brand A's light", len(panelTokens))
		}
		picked.Set(true)
		tt.Frame()
		last := panelTokens[len(panelTokens)-1]
		if *last != *b.Tokens(true) {
			t.Fatalf("panel tokens after switch = Dark %v BgLayout %+v, want brand B's dark", last.Dark, last.BgLayout)
		}
	})
}

func TestStyleRuleIsolatedAcrossWindows(t *testing.T) {
	shared := ui.NewSignal(false)
	lightA, darkA := s.RGB(11, 111, 11), s.RGB(12, 112, 12)
	lightB, darkB := s.RGB(21, 121, 21), s.RGB(22, 122, 22)
	fillA, fillB := s.RGB(31, 131, 31), s.RGB(41, 141, 41)
	lightAT, darkAT := *theme.Light(), *theme.Dark()
	lightAT.BgLayout, darkAT.BgLayout = lightA, darkA
	lightAT.FillTertiary, darkAT.FillTertiary = fillA, fillA
	cfgA := theme.NewConfig(lightAT, darkAT)
	lightBT, darkBT := *theme.Light(), *theme.Dark()
	lightBT.BgLayout, darkBT.BgLayout = lightB, darkB
	lightBT.FillTertiary, darkBT.FillTertiary = fillB, fillB
	cfgB := theme.NewConfig(lightBT, darkBT)

	rule := func(tk *theme.Tokens) s.Attr {
		if shared.Get() {
			return s.Background(tk.FillTertiary)
		}
		return s.Background(tk.BgLayout)
	}
	ttA := ui.NewTester(func() {
		cfgA.Apply()
		box40(rule)
	}, 80, 80)
	ttB := ui.NewTester(func() {
		cfgB.Apply()
		box40(rule)
	}, 80, 80)

	if got := pixelAt(ttA, 80, 10, 10); got != lightA {
		t.Fatalf("window A pixel = %+v, want %+v", got, lightA)
	}
	if got := pixelAt(ttB, 80, 10, 10); got != lightB {
		t.Fatalf("window B pixel = %+v, want %+v", got, lightB)
	}
	shared.Set(true)
	ttA.Frame()
	ttB.Frame()
	if got := pixelAt(ttA, 80, 10, 10); got != fillA {
		t.Fatalf("window A pixel after shared signal = %+v, want its own fill %+v", got, fillA)
	}
	if got := pixelAt(ttB, 80, 10, 10); got != fillB {
		t.Fatalf("window B pixel after shared signal = %+v, want its own fill %+v", got, fillB)
	}
	ttA.SetDark(true)
	if got := pixelAt(ttA, 80, 10, 10); got != fillA {
		t.Fatalf("window A pixel after its own dark = %+v, want its own fill %+v", got, fillA)
	}
	if got := pixelAt(ttB, 80, 10, 10); got != fillB {
		t.Fatalf("window B pixel after A's dark = %+v, want its own fill %+v", got, fillB)
	}
}

func TestTokensForDimmedIdentity(t *testing.T) {
	// MyGo's dimmed copy, as ui/windowstate.go makes it.
	dimmedOf := func(th *ui.Theme) *ui.Theme {
		d := *th
		a := th.Resolve(th.InactiveAccent)
		d.Accent, d.AccentHover, d.AccentPressed = a, a, a
		d.Selection = a
		d.Selection.A = th.Resolve(th.Selection).A
		return &d
	}

	// NewConfig leaves TooltipDelay as the tokens set it, for MyGo's default
	// delay, and custom values stay exact.
	light := *theme.Light()
	dark := *theme.Dark()
	cfg := theme.NewConfig(light, dark)
	if d := cfg.Theme(false).TooltipDelay; d != 0 {
		t.Fatalf("light TooltipDelay = %v, want 0 for MyGo's default", d)
	}
	if d := cfg.Theme(true).TooltipDelay; d != 0 {
		t.Fatalf("dark TooltipDelay = %v, want 0 for MyGo's default", d)
	}
	cfg.Theme(false).TooltipDelay = 1500 * time.Millisecond
	cfg.Theme(true).TooltipDelay = 2500 * time.Millisecond
	if got := theme.TokensFor(cfg.Theme(false)).Primary; got != theme.Light().Primary {
		t.Fatalf("custom TooltipDelay changed the tokens: Primary = %+v", got)
	}
	if d := cfg.Theme(false).TooltipDelay; d != 1500*time.Millisecond {
		t.Fatalf("light TooltipDelay after TokensFor = %v, want 1500ms", d)
	}
	if d := cfg.Theme(true).TooltipDelay; d != 2500*time.Millisecond {
		t.Fatalf("dark TooltipDelay after TokensFor = %v, want 2500ms", d)
	}

	// A dimmed copy of the one registered theme with its fields resolves its
	// brand's tokens, custom TooltipDelay included.
	brandLight, brandDark := *theme.Light(), *theme.Dark()
	brandLight.BgLayout, brandDark.BgLayout = s.RGB(1, 2, 3), s.RGB(3, 2, 1)
	brandLight.Primary, brandDark.Primary = s.RGB(200, 0, 0), s.RGB(0, 200, 0)
	brand := theme.NewConfig(brandLight, brandDark)
	brand.Theme(false).TooltipDelay = 1700 * time.Millisecond
	dimmed := dimmedOf(brand.Theme(false))
	if got := theme.TokensFor(dimmed); *got != *brand.Tokens(false) {
		t.Fatalf("dimmed brand tokens = Primary %+v BgLayout %+v, want the brand's light tokens", got.Primary, got.BgLayout)
	}

	// Two Configs that differ only in accent make the same dimmed copy: it
	// cannot be either's for certain, so Lobe UI's defaults answer instead.
	baseLight, baseDark := *theme.Light(), *theme.Dark()
	baseLight.BgLayout, baseDark.BgLayout = s.RGB(7, 8, 9), s.RGB(9, 8, 7)
	aLight, bLight := baseLight, baseLight
	aLight.Primary, bLight.Primary = s.RGB(200, 0, 0), s.RGB(0, 0, 200)
	cfgA := theme.NewConfig(aLight, baseDark)
	cfgB := theme.NewConfig(bLight, baseDark)
	if got := theme.TokensFor(dimmedOf(cfgA.Theme(false))); *got != *theme.Light() {
		t.Fatalf("ambiguous dimmed tokens = Primary %+v BgLayout %+v, want Lobe UI's light defaults", got.Primary, got.BgLayout)
	}
	_ = cfgB

	// The same through an inactive window's Painter.Theme.
	var painterTheme *ui.Theme
	tt := ui.NewTester(func() {
		brand.Apply()
		ui.Box().Style(s.Width(40), s.Height(40)).Draw(func(p *ui.Painter, r ui.Rect) {
			painterTheme = p.Theme()
		})
	}, 80, 80)
	tt.SetWindowActive(false)
	if painterTheme == nil {
		t.Fatal("the draw saw no theme")
	}
	if got := theme.TokensFor(painterTheme); *got != *brand.Tokens(false) {
		t.Fatalf("inactive draw tokens = Primary %+v BgLayout %+v, want the brand's light tokens", got.Primary, got.BgLayout)
	}
	// A Scope's own theme resolves its brand's tokens while inactive too.
	var scopedPainterTheme *ui.Theme
	ttScope := ui.NewTester(func() {
		theme.Apply()
		theme.Scope(brand.Theme(false)).Children(func() {
			ui.Box().Style(s.Width(40), s.Height(40)).Draw(func(p *ui.Painter, r ui.Rect) {
				scopedPainterTheme = p.Theme()
			})
		})
	}, 80, 80)
	ttScope.SetWindowActive(false)
	if scopedPainterTheme == nil {
		t.Fatal("the scoped draw saw no theme")
	}
	if got := theme.TokensFor(scopedPainterTheme); *got != *brand.Tokens(false) {
		t.Fatalf("scoped inactive draw tokens = Primary %+v BgLayout %+v, want the brand's light tokens", got.Primary, got.BgLayout)
	}

	// An unregistered theme still takes Lobe UI's defaults.
	var unregistered *ui.Theme
	tt2 := ui.NewTester(func() {
		theme.Apply()
		ui.Current().SetTheme(ui.DarkTheme())
		unregistered = ui.Current().Theme()
	}, 40, 40)
	if got := theme.TokensFor(unregistered); *got != *theme.Dark() {
		t.Fatalf("unregistered theme tokens = Dark %v, want Lobe UI's dark", got.Dark)
	}
	_ = tt2
}

func TestThemeWindowLifetime(t *testing.T) {
	gc := func() {
		runtime.GC()
		runtime.GC()
	}

	t.Run("a dropped window lets its context, scope theme and config go", func(t *testing.T) {
		var (
			ctxWeak   weak.Pointer[ui.Context]
			scopeWeak weak.Pointer[ui.Theme]
			cfgWeak   weak.Pointer[ui.Theme]
		)
		func() {
			light, dark := *theme.Light(), *theme.Dark()
			light.BgLayout, dark.BgLayout = s.RGB(51, 52, 53), s.RGB(53, 52, 51)
			cfg := theme.NewConfig(light, dark)
			cfgWeak = weak.Make(cfg.Theme(false))
			_ = ui.NewTester(func() {
				cfg.Apply()
				ctxWeak = weak.Make(ui.Current())
				theme.Scope(func() *ui.Theme { return cfg.Theme(false) }).Children(func() {
					scopeWeak = weak.Make(ui.Current().Theme())
					ui.Box().Style(s.Width(20), s.Height(20), theme.Style(bgRule))
				})
			}, 40, 40)
		}()
		gc()
		if ctxWeak.Value() != nil {
			t.Fatal("a *ui.Context outlived its dropped window")
		}
		if scopeWeak.Value() != nil {
			t.Fatal("a scope's theme outlived its dropped window")
		}
		if cfgWeak.Value() != nil {
			t.Fatal("a temporary Config's theme outlived its dropped window")
		}
	})

	t.Run("a window dropped with a probe posted lets its context go", func(t *testing.T) {
		var ctxWeak weak.Pointer[ui.Context]
		func() {
			shown := ui.NewSignal(false)
			tt := ui.NewTester(func() {
				theme.Apply()
				ui.Show(shown, func() {
					ctxWeak = weak.Make(ui.Current())
					ui.Box().Style(s.Width(20), s.Height(20), theme.Style(bgRule))
				})
			}, 40, 40)
			// The branch, and Style's one-shot probe Post with it, are made
			// after the Tester's last frame: nothing runs the Post.
			shown.Set(true)
			_ = tt
		}()
		gc()
		if ctxWeak.Value() != nil {
			t.Fatal("a *ui.Context outlived a window dropped with a posted probe")
		}
	})

	t.Run("a scope removed from a live window is collected", func(t *testing.T) {
		shown := ui.NewSignal(true)
		var scopeWeak weak.Pointer[ui.Theme]
		tt := ui.NewTester(func() {
			theme.Apply()
			ui.Show(shown, func() {
				theme.Scope(func() *ui.Theme {
					light := *theme.Light()
					light.BgLayout = s.RGB(61, 62, 63)
					return light.Theme()
				}).Children(func() {
					scopeWeak = weak.Make(ui.Current().Theme())
					ui.Box().Style(s.Width(20), s.Height(20), theme.Style(bgRule))
				})
			})
		}, 40, 40)
		if scopeWeak.Value() == nil {
			t.Fatal("the scope's theme was collected while shown")
		}
		shown.Set(false)
		tt.Frame()
		gc()
		if scopeWeak.Value() != nil {
			t.Fatal("a removed scope's theme was not collected")
		}
	})

	t.Run("temporary configs are collected", func(t *testing.T) {
		var weaks []weak.Pointer[ui.Theme]
		func() {
			for i := range 8 {
				light, dark := *theme.Light(), *theme.Dark()
				light.BgLayout = s.RGB(uint8(100+i), 0, 0)
				cfg := theme.NewConfig(light, dark)
				weaks = append(weaks, weak.Make(cfg.Theme(false)), weak.Make(cfg.Theme(true)))
			}
		}()
		gc()
		for i, w := range weaks {
			if w.Value() != nil {
				t.Fatalf("temporary Config theme %d was not collected", i)
			}
		}
	})
}

func TestDeriveThemeKeepsTokenProvenance(t *testing.T) {
	baseLight, baseDark := *theme.Light(), *theme.Dark()
	baseLight.BgLayout, baseDark.BgLayout = s.RGB(71, 72, 73), s.RGB(73, 72, 71)
	baseLight.Primary, baseDark.Primary = s.RGB(210, 0, 0), s.RGB(0, 210, 0)
	cfg := theme.NewConfig(baseLight, baseDark)

	derivedBg := s.RGB(81, 82, 83)
	derived := theme.DeriveTheme(cfg.Theme(false), func(th *ui.Theme, tk *theme.Tokens) {
		th.Accent = s.Transparent
		th.Background = derivedBg
		tk.BgLayout = derivedBg
	})
	if got := theme.TokensFor(derived).Primary; got != cfg.Tokens(false).Primary {
		t.Fatalf("derived Primary = %+v, want the brand's %+v", got, cfg.Tokens(false).Primary)
	}
	if got := theme.TokensFor(derived).BgLayout; got != derivedBg {
		t.Fatalf("derived BgLayout = %+v, want %+v", got, derivedBg)
	}

	tt := ui.NewTester(func() {
		theme.Apply()
		theme.Scope(derived).Children(func() { box40(bgRule) })
	}, 80, 80)
	if got := pixelAt(tt, 80, 10, 10); got != derivedBg {
		t.Fatalf("scope of a derived theme pixel = %+v, want %+v", got, derivedBg)
	}
}

func TestTokensAndThemeReaders(t *testing.T) {
	t.Run("at the window", func(t *testing.T) {
		light, dark := *theme.Light(), *theme.Dark()
		light.BgLayout, dark.BgLayout = s.RGB(91, 92, 93), s.RGB(93, 92, 91)
		cfg := theme.NewConfig(light, dark)
		var tokens *theme.Tokens
		var th *ui.Theme
		tt := ui.NewTester(func() {
			cfg.Apply()
			tokensReader := theme.TokensReader()
			themeReader := theme.ThemeReader()
			ui.Effect(func() {
				tokens = tokensReader.Get()
				th = themeReader.Get()
			})
		}, 80, 80)
		if tokens == nil || th == nil {
			t.Fatal("the readers gave nothing")
		}
		if *tokens != *cfg.Tokens(false) {
			t.Fatalf("tokens = Dark %v BgLayout %+v, want the window's light", tokens.Dark, tokens.BgLayout)
		}
		if th != cfg.Theme(false) {
			t.Fatal("the theme reader did not give the window's own theme")
		}
		tt.SetDark(true)
		if *tokens != *cfg.Tokens(true) {
			t.Fatalf("tokens after dark = Dark %v BgLayout %+v, want the window's dark", tokens.Dark, tokens.BgLayout)
		}
		if th != cfg.Theme(true) {
			t.Fatal("the theme reader did not follow the window's dark theme")
		}
	})

	t.Run("inside a scope", func(t *testing.T) {
		window := scopeConfig(s.RGB(3, 3, 3), s.RGB(4, 4, 4))
		scoped := scopeConfig(s.RGB(101, 102, 103), s.RGB(103, 102, 101))
		var tokens *theme.Tokens
		var th, shown *ui.Theme
		ui.NewTester(func() {
			window.Apply()
			theme.Scope(scoped.Theme(false)).Children(func() {
				shown = ui.Current().Theme()
				tokensReader := theme.TokensReader()
				themeReader := theme.ThemeReader()
				tokens, th = tokensReader.Get(), themeReader.Get()
			})
		}, 40, 40)
		if *tokens != *scoped.Tokens(false) {
			t.Fatalf("scope tokens = Dark %v BgLayout %+v, want the scope's light", tokens.Dark, tokens.BgLayout)
		}
		if th != shown {
			t.Fatal("the theme reader did not give the theme the subtree shows")
		}
	})
}

func TestScopeDynamicNilTransitions(t *testing.T) {
	winLight, winDark := s.RGB(21, 31, 41), s.RGB(51, 61, 71)
	win := scopeConfig(winLight, winDark)
	brandLight, brandDark := s.RGB(210, 40, 90), s.RGB(40, 180, 220)
	brand := scopeConfig(brandLight, brandDark)

	override := ui.NewSignal[*ui.Theme](nil)
	tt := ui.NewTester(func() {
		win.Apply()
		theme.Scope(override).Style(s.Width(40), s.Height(40)).Children(func() {
			ui.Box().Style(
				s.Width(40), s.Height(40),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgLayout) }),
			)
		})
	}, 40, 40)

	// Starts nil -> inherits window light.
	if got := pixelAt(tt, 40, 20, 20); got != winLight {
		t.Fatalf("initial nil = %+v, want window light %+v", got, winLight)
	}
	// Window flips while nil -> follows window dark.
	tt.SetDark(true)
	if got := pixelAt(tt, 40, 20, 20); got != winDark {
		t.Fatalf("nil after window dark = %+v, want window dark %+v", got, winDark)
	}
	// Dynamic source switches nil -> brandLight -> must bind to scope, not stay on window.
	override.Set(brand.Theme(false))
	tt.Frame()
	if got := pixelAt(tt, 40, 20, 20); got != brandLight {
		t.Fatalf("nil -> brandLight = %+v, want %+v", got, brandLight)
	}
	// Switch to brandDark.
	override.Set(brand.Theme(true))
	tt.Frame()
	if got := pixelAt(tt, 40, 20, 20); got != brandDark {
		t.Fatalf("brandLight -> brandDark = %+v, want %+v", got, brandDark)
	}
	// Switch back to nil -> inherits current window dark again.
	override.Set(nil)
	tt.Frame()
	if got := pixelAt(tt, 40, 20, 20); got != winDark {
		t.Fatalf("brandDark -> nil = %+v, want window dark %+v", got, winDark)
	}
	// Window flips back to light while nil -> follows window light.
	tt.SetDark(false)
	if got := pixelAt(tt, 40, 20, 20); got != winLight {
		t.Fatalf("nil after window light = %+v, want window light %+v", got, winLight)
	}
}

func TestM1ReviewRegressions(t *testing.T) {
	t.Run("dimmed lookup is race-free during concurrent scope updates", func(t *testing.T) {
		win := scopeConfig(s.RGB(11, 22, 33), s.RGB(44, 55, 66))
		altA := scopeConfig(s.RGB(111, 22, 33), s.RGB(144, 55, 66))
		altB := scopeConfig(s.RGB(211, 22, 33), s.RGB(244, 55, 66))
		src := ui.NewSignal(altA.Theme(false))
		tt := ui.NewTester(func() {
			win.Apply()
			theme.Scope(src).Style(s.Width(40), s.Height(40)).Children(func() {
				box40(bgRule)
			})
		}, 40, 40)

		// Dimmed probe matching altA's fields (forces dimmedTokens scan).
		probe := *altA.Theme(false)
		probe.Accent = probe.InactiveAccent
		probe.AccentHover = probe.InactiveAccent
		probe.AccentPressed = probe.InactiveAccent
		sel := probe.InactiveAccent
		sel.A = altA.Theme(false).Resolve(altA.Theme(false).Selection).A
		probe.Selection = sel

		done := make(chan struct{})
		go func() {
			defer close(done)
			for range 200 {
				_ = theme.TokensFor(&probe)
			}
		}()
		for i := range 100 {
			if i%2 == 0 {
				src.Set(altB.Theme(false))
			} else {
				src.Set(altA.Theme(false))
			}
			tt.Frame()
		}
		<-done
	})

	t.Run("inactive derived scope differing only in Primary never returns window tokens", func(t *testing.T) {
		winL, winD := *theme.Light(), *theme.Dark()
		winL.BgLayout = s.RGB(19, 29, 39)
		winL.Primary = s.RGB(153, 50, 60)
		winCfg := theme.NewConfig(winL, winD)

		scopedPrimary := s.RGB(5, 90, 95)
		derived := theme.DeriveTheme(winCfg.Theme(false), func(th *ui.Theme, tk *theme.Tokens) {
			tk.Primary = scopedPrimary
			th.Accent = scopedPrimary
		})

		var drawPrimary, readerPrimary s.Color
		tt := ui.NewTester(func() {
			winCfg.Apply()
			theme.Scope(derived).Style(s.Width(40), s.Height(40)).Children(func() {
				tkReader := theme.TokensReader()
				ui.Box().Style(s.Width(40), s.Height(40)).Draw(func(p *ui.Painter, r ui.Rect) {
					drawPrimary = theme.TokensFor(p.Theme()).Primary
					readerPrimary = tkReader.Get().Primary
					p.Fill(r, readerPrimary, 0)
				})
			})
		}, 40, 40)

		if drawPrimary != scopedPrimary || readerPrimary != scopedPrimary {
			t.Fatalf("active draw=%+v reader=%+v, want scoped %+v", drawPrimary, readerPrimary, scopedPrimary)
		}
		tt.SetWindowActive(false)
		tt.Frame()
		// TokensFor(p.Theme()) is ambiguous between window and derived scope once
		// MyGo dims Accent, so it must fall back to defaults — NEVER return the
		// window's Primary (153, 50, 60). TokensReader() still resolves exact scope tokens.
		if drawPrimary == winL.Primary {
			t.Fatalf("inactive TokensFor(p.Theme()) leaked window Primary %+v", drawPrimary)
		}
		if drawPrimary != theme.Light().Primary {
			t.Fatalf("inactive ambiguous TokensFor(p.Theme()) = %+v, want default %+v", drawPrimary, theme.Light().Primary)
		}
		if readerPrimary != scopedPrimary {
			t.Fatalf("inactive TokensReader() = %+v, want exact scope %+v", readerPrimary, scopedPrimary)
		}
	})

	t.Run("readers and Inherit stay pinned inside bare ui.Themed and TokensReader returns copies", func(t *testing.T) {
		win := scopeConfig(s.RGB(12, 13, 14), s.RGB(212, 213, 214))
		fixed := scopeConfig(s.RGB(77, 88, 99), s.RGB(177, 188, 199))

		var winTkReader ui.Reader[*theme.Tokens]
		var subTkReader ui.Reader[*theme.Tokens]
		var subThReader ui.Reader[*ui.Theme]
		tt := ui.NewTester(func() {
			win.Apply()
			winTkReader = theme.TokensReader()
			ui.Themed(fixed.Theme(false)).Style(s.Width(40), s.Height(40)).Children(func() {
				subTkReader = theme.TokensReader()
				subThReader = theme.ThemeReader()
				theme.Inherit().Style(s.Width(40), s.Height(40)).Children(func() {
					box40(bgRule)
				})
			})
		}, 40, 40)

		// Copy guarantee at window level.
		first := winTkReader.Get()
		first.Primary = s.RGB(255, 0, 128)
		if second := winTkReader.Get(); second.Primary == s.RGB(255, 0, 128) {
			t.Fatal("mutating TokensReader().Get() mutated subsequent Get() result")
		}

		if got := pixelAt(tt, 40, 20, 20); got != bgOf(fixed, false) {
			t.Fatalf("initial Inherit inside bare ui.Themed = %+v, want %+v", got, bgOf(fixed, false))
		}
		// Flip window to dark: Inherit(), TokensReader(), and ThemeReader() inside
		// the bare fixed ui.Themed must stay on fixed light.
		tt.SetDark(true)
		if got := pixelAt(tt, 40, 20, 20); got != bgOf(fixed, false) {
			t.Fatalf("Inherit after window dark = %+v, want fixed light %+v", got, bgOf(fixed, false))
		}
		if got := subTkReader.Get().BgLayout; got != bgOf(fixed, false) {
			t.Fatalf("TokensReader after window dark = %+v, want fixed light %+v", got, bgOf(fixed, false))
		}
		if got := subThReader.Get(); got != fixed.Theme(false) {
			t.Fatalf("ThemeReader after window dark = %p, want fixed light %p", got, fixed.Theme(false))
		}
	})

	t.Run("window-level readers follow SetTheme called before first read", func(t *testing.T) {
		win := scopeConfig(s.RGB(25, 35, 45), s.RGB(225, 235, 245))
		var tkReader ui.Reader[*theme.Tokens]
		var thReader ui.Reader[*ui.Theme]
		tt := ui.NewTester(func() {
			win.Apply()
			tkReader = theme.TokensReader()
			thReader = theme.ThemeReader()
			// Flip the window theme after creating the readers and before their
			// first Get/Peek: the posted probe must not misclassify this as a
			// bare ui.Themed subtree.
			ui.Current().SetTheme(win.Theme(true))
		}, 40, 40)
		tt.Frame()
		if got := thReader.Get(); got != win.Theme(true) {
			t.Fatalf("ThemeReader after immediate SetTheme(dark) = %p, want dark %p", got, win.Theme(true))
		}
		if got := tkReader.Get().BgLayout; got != bgOf(win, true) {
			t.Fatalf("TokensReader after immediate SetTheme(dark) = %+v, want dark %+v", got, bgOf(win, true))
		}
	})

	t.Run("static theme.Scope starting on window theme stays pinned across window flip", func(t *testing.T) {
		win := scopeConfig(s.RGB(31, 41, 51), s.RGB(231, 241, 251))
		var subTkReader ui.Reader[*theme.Tokens]
		var subThReader ui.Reader[*ui.Theme]
		tt := ui.NewTester(func() {
			win.Apply()
			theme.Scope(win.Theme(false)).Style(s.Width(40), s.Height(40)).Children(func() {
				subTkReader = theme.TokensReader()
				subThReader = theme.ThemeReader()
				theme.Inherit().Style(s.Width(40), s.Height(40)).Children(func() {
					box40(bgRule)
				})
			})
		}, 40, 40)
		tt.SetDark(true)
		if got := pixelAt(tt, 40, 20, 20); got != bgOf(win, false) {
			t.Fatalf("Inherit inside Scope(winLight) after window dark = %+v, want light %+v", got, bgOf(win, false))
		}
		if got := subTkReader.Get().BgLayout; got != bgOf(win, false) {
			t.Fatalf("TokensReader inside Scope(winLight) after window dark = %+v, want light %+v", got, bgOf(win, false))
		}
		if subThReader.Get().Dark {
			t.Fatal("ThemeReader inside Scope(winLight) switched to dark after window flip")
		}
	})

	t.Run("theme.Scope stays pinned even if window SetTheme runs before first frame", func(t *testing.T) {
		win := scopeConfig(s.RGB(35, 45, 55), s.RGB(235, 245, 255))
		fixed := scopeConfig(s.RGB(85, 95, 105), s.RGB(185, 195, 205))
		var subTkReader ui.Reader[*theme.Tokens]
		var subThReader ui.Reader[*ui.Theme]
		tt := ui.NewTester(func() {
			win.Apply()
			theme.Scope(fixed.Theme(false)).Style(s.Width(40), s.Height(40)).Children(func() {
				subTkReader = theme.TokensReader()
				subThReader = theme.ThemeReader()
				theme.Inherit().Style(s.Width(40), s.Height(40)).Children(func() {
					box40(bgRule)
				})
			})
			ui.Current().SetTheme(win.Theme(true))
		}, 40, 40)
		tt.Frame()
		if got := pixelAt(tt, 40, 20, 20); got != bgOf(fixed, false) {
			t.Fatalf("Inherit inside Scope after immediate SetTheme(dark) = %+v, want fixed light %+v", got, bgOf(fixed, false))
		}
		if got := subTkReader.Get().BgLayout; got != bgOf(fixed, false) {
			t.Fatalf("TokensReader inside Scope after immediate SetTheme(dark) = %+v, want fixed light %+v", got, bgOf(fixed, false))
		}
		if subThReader.Get().Dark {
			t.Fatal("ThemeReader inside Scope switched to dark after immediate SetTheme(dark)")
		}
	})
}
