package theme

import (
	"runtime"
	"testing"
	"time"
	"weak"

	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func brand() *Config {
	light, dark := *Light(), *Dark()
	light.Primary, light.PrimaryHover, light.PrimaryActive = style.Hex("#0559ff"), style.Hex("#044ee0"), style.Hex("#0343c2")
	dark.Primary, dark.PrimaryHover, dark.PrimaryActive = style.Hex("#1e61e6"), style.Hex("#1c5ad6"), style.Hex("#174bb3")
	light.PrimaryForeground, dark.PrimaryForeground = light.TextLightSolid, dark.TextLightSolid
	return NewConfig(light, dark)
}

func TestDefaultTokensKeepLobeUIPrimaryForeground(t *testing.T) {
	for _, tk := range []*Tokens{Light(), Dark()} {
		if tk.PrimaryForeground != tk.BgLayout {
			t.Errorf("dark=%v PrimaryForeground = %+v, want BgLayout %+v", tk.Dark, tk.PrimaryForeground, tk.BgLayout)
		}
	}
}

func TestConfigTokensFollowAppearance(t *testing.T) {
	cfg := brand()
	var got *Tokens
	tt := ui.NewTester(func() {
		cfg.Apply()
		ui.Effect(func() { got = Of() })
	}, 100, 100)
	if got.Dark || got.Primary != style.Hex("#0559ff") || got.PrimaryForeground != got.TextLightSolid {
		t.Errorf("light tokens = Dark %v Primary %+v PrimaryForeground %+v", got.Dark, got.Primary, got.PrimaryForeground)
	}
	tt.SetDark(true)
	if !got.Dark || got.Primary != style.Hex("#1e61e6") {
		t.Errorf("dark tokens = Dark %v Primary %+v", got.Dark, got.Primary)
	}
}

func TestConfigSetsTheWindowTheme(t *testing.T) {
	cfg := brand()
	var accent, text style.Color
	ui.NewTester(func() {
		cfg.Apply()
		accent, text = ui.Current().Theme().Accent, ui.Current().Theme().AccentText
	}, 100, 100)
	if accent != style.Hex("#0559ff") || text != Light().TextLightSolid {
		t.Errorf("theme accent %+v on %+v, want brand primary under TextLightSolid", accent, text)
	}
}

func TestTokensOfFollowsAThemedSubtree(t *testing.T) {
	cfg := brand()
	var outside, inside *Tokens
	ui.NewTester(func() {
		Apply()
		outside = Of()
		ui.Themed(cfg.Theme(true)).Children(func() { inside = Of() })
	}, 100, 100)
	if outside.Primary != Light().Primary {
		t.Errorf("outside Primary = %+v, want Lobe UI's %+v", outside.Primary, Light().Primary)
	}
	if !inside.Dark || inside.Primary != style.Hex("#1e61e6") {
		t.Errorf("inside = Dark %v Primary %+v, want the brand's dark tokens", inside.Dark, inside.Primary)
	}
}

func TestTokensOfAnotherThemeUsesLobeUIDefaults(t *testing.T) {
	var got *Tokens
	ui.NewTester(func() {
		ui.Current().SetTheme(ui.DarkTheme())
		got = Of()
	}, 100, 100)
	if *got != *Dark() {
		t.Error("a theme no Config made should take Lobe UI's dark tokens")
	}
}

func TestConfigTokensAreCopies(t *testing.T) {
	cfg := brand()
	cfg.Tokens(false).Primary = style.Hex("#ff0000")
	if cfg.Tokens(false).Primary != style.Hex("#0559ff") {
		t.Error("changing returned tokens changed the Config")
	}
	if NewConfig(*Dark(), *Dark()).Tokens(false).Dark {
		t.Error("NewConfig should mark the light set as light")
	}
}

func TestOfRequiresAWindow(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("Of outside a window did not panic")
		}
	}()
	Of()
}

func TestStyleFollowsWindowAppearanceAndTokensForHandlesInactiveDraw(t *testing.T) {
	redL, redD := *Light(), *Dark()
	redL.Primary = style.RGB(240, 32, 0)
	redD.Primary = style.RGB(0, 64, 240)
	cfg := NewConfig(redL, redD)
	cfg.Theme(false).TooltipDelay = 2 * time.Second

	pxAt := func(tt *ui.Tester) style.Color {
		img := tt.Image()
		scale := img.Bounds().Dx() / 100
		p := img.RGBAAt(10*scale, 10*scale)
		return style.RGB(p.R, p.G, p.B)
	}

	// Style can be prepared before any window exists and still follows
	// window appearance once applied inside a view. Each window makes its own
	// attribute, as it must: an attribute made outside a window has no window
	// of its own to follow, so windows sharing one cannot stay isolated.
	rule := func(tk *Tokens) style.Attr {
		return style.Background(tk.Primary)
	}
	tt := ui.NewTester(func() {
		cfg.Apply()
		ui.Box().Style(
			style.Width(40),
			style.Height(40),
			Style(rule),
		)
	}, 100, 100)
	if got := pxAt(tt); got != style.RGB(240, 32, 0) {
		t.Fatalf("light pixel = %+v, want red", got)
	}
	tt.SetDark(true)
	if got := pxAt(tt); got != style.RGB(0, 64, 240) {
		t.Fatalf("dark pixel = %+v, want blue", got)
	}

	// The same rule makes another window's attribute in its own Config, and
	// uses the second window's theme, not the first.
	greenL, greenD := *Light(), *Dark()
	greenL.Primary = style.RGB(0, 180, 64)
	greenCfg := NewConfig(greenL, greenD)
	ttSecond := ui.NewTester(func() {
		greenCfg.Apply()
		ui.Box().Style(
			style.Width(40),
			style.Height(40),
			Style(rule),
		)
	}, 100, 100)
	if got := pxAt(ttSecond); got != style.RGB(0, 180, 64) {
		t.Fatalf("second window pixel = %+v, want green", got)
	}

	// Custom Draw using TokensFor(p.Theme()) keeps brand Primary while the
	// window is inactive, even with a custom TooltipDelay.
	ttDraw := ui.NewTester(func() {
		cfg.Apply()
		ui.Box().Style(style.Width(40), style.Height(40)).Draw(func(p *ui.Painter, r ui.Rect) {
			p.Fill(r, TokensFor(p.Theme()).Primary, 0)
		})
	}, 100, 100)
	if got := pxAt(ttDraw); got != style.RGB(240, 32, 0) {
		t.Fatalf("active draw pixel = %+v, want red", got)
	}
	ttDraw.SetWindowActive(false)
	if got := pxAt(ttDraw); got != style.RGB(240, 32, 0) {
		t.Fatalf("inactive draw pixel = %+v, want red", got)
	}

	// A ui.Themed subtree whose Config differs from the default window theme
	// only in Primary has no exact tokens while the window is inactive:
	// MyGo's dimmed() erases the accent fields, so every theme derived from
	// Light() but in Primary makes the very same dimmed copy. TokensFor falls
	// back to Lobe UI's defaults then rather than pick one of several brands.
	onlyPrimaryL, onlyPrimaryD := *Light(), *Dark()
	onlyPrimaryL.Primary = style.RGB(240, 32, 0)
	onlyPrimaryCfg := NewConfig(onlyPrimaryL, onlyPrimaryD)
	ttSubtree := ui.NewTester(func() {
		Apply()
		ui.Themed(onlyPrimaryCfg.Theme(false)).Children(func() {
			ui.Box().Style(style.Width(40), style.Height(40)).Draw(func(p *ui.Painter, r ui.Rect) {
				p.Fill(r, TokensFor(p.Theme()).Primary, 0)
			})
		})
	}, 100, 100)
	if got := pxAt(ttSubtree); got != style.RGB(240, 32, 0) {
		t.Fatalf("active themed subtree draw pixel = %+v, want red", got)
	}
	ttSubtree.SetWindowActive(false)
	if got := pxAt(ttSubtree); got != Light().Primary {
		t.Fatalf("inactive ambiguous themed subtree draw pixel = %+v, want Lobe UI's default %+v", got, Light().Primary)
	}

	// A subtree whose Config differs from every other in a field the dimmed
	// copy keeps still resolves its own tokens while inactive.
	uniqueL, uniqueD := *Light(), *Dark()
	uniqueL.Primary = style.RGB(240, 32, 0)
	uniqueL.BgLayout = style.RGB(17, 34, 51)
	uniqueCfg := NewConfig(uniqueL, uniqueD)
	ttUnique := ui.NewTester(func() {
		Apply()
		ui.Themed(uniqueCfg.Theme(false)).Children(func() {
			ui.Box().Style(style.Width(40), style.Height(40)).Draw(func(p *ui.Painter, r ui.Rect) {
				p.Fill(r, TokensFor(p.Theme()).Primary, 0)
			})
		})
	}, 100, 100)
	if got := pxAt(ttUnique); got != style.RGB(240, 32, 0) {
		t.Fatalf("active unique themed subtree draw pixel = %+v, want red", got)
	}
	ttUnique.SetWindowActive(false)
	if got := pxAt(ttUnique); got != style.RGB(240, 32, 0) {
		t.Fatalf("inactive unique themed subtree draw pixel = %+v, want red", got)
	}

	// Unregistered theme copies (custom accent or partially dimmed without
	// Selection dimmed) must fall back to Lobe defaults.
	unregistered := Light().Theme()
	unregistered.Accent = style.RGB(0, 200, 0)
	if got := TokensFor(unregistered).Primary; got != Light().Primary {
		t.Fatalf("unregistered theme Primary = %+v, want default %+v", got, Light().Primary)
	}
	redCopy := *cfg.Theme(false)
	ia := redCopy.Resolve(redCopy.InactiveAccent)
	redCopy.Accent, redCopy.AccentHover, redCopy.AccentPressed = ia, ia, ia
	if got := TokensFor(&redCopy).Primary; got != Light().Primary {
		t.Fatalf("partially dimmed unregistered copy Primary = %+v, want default %+v", got, Light().Primary)
	}

	// Apply must not retain window contexts globally.
	var weakCtx weak.Pointer[ui.Context]
	func() {
		_ = ui.NewTester(func() {
			Apply()
			weakCtx = weak.Make(ui.Current())
		}, 40, 40)
	}()
	runtime.GC()
	runtime.GC()
	if weakCtx.Value() != nil {
		t.Fatal("Apply retained *ui.Context after Tester was dropped")
	}
}

func TestStyleFollowsImmediateThemeFlipWithoutLatching(t *testing.T) {
	light, dark := *Light(), *Dark()
	light.BgContainer = style.RGB(240, 240, 240)
	dark.BgContainer = style.RGB(18, 22, 28)
	cfg := NewConfig(light, dark)

	var ctx *ui.Context
	tt := ui.NewTester(func() {
		ctx = ui.Current()
		ctx.SetTheme(cfg.Theme(false))
		ui.Box().Style(
			style.Width(40),
			style.Height(40),
			Style(func(tk *Tokens) style.Attr {
				return style.Background(tk.BgContainer)
			}),
		)
		// Flip theme synchronously before any Post runs.
		ctx.SetTheme(cfg.Theme(true))
	}, 80, 80)

	pxAt := func() style.Color {
		c := tt.Image().RGBAAt(20, 20)
		return style.RGBA(c.R, c.G, c.B, float32(c.A)/255)
	}
	if got := pxAt(); got != dark.BgContainer {
		t.Fatalf("after immediate SetTheme(dark), pixel = %+v, want %+v", got, dark.BgContainer)
	}
	ctx.SetTheme(cfg.Theme(false))
	tt.Frame()
	if got := pxAt(); got != light.BgContainer {
		t.Fatalf("after subsequent SetTheme(light), pixel = %+v, want %+v", got, light.BgContainer)
	}
}

func TestScopedStylePreservesPaletteOnRootThemeFlip(t *testing.T) {
	light, dark := *Light(), *Dark()
	light.BgContainer = style.RGB(235, 240, 245)
	dark.BgContainer = style.RGB(20, 24, 30)
	rootCfg := NewConfig(light, dark)

	scopedL, scopedD := *Light(), *Dark()
	scopedL.BgContainer = style.RGB(224, 48, 36)
	scopedCfg := NewConfig(scopedL, scopedD)

	var ctx *ui.Context
	tt := ui.NewTester(func() {
		ctx = ui.Current()
		ctx.SetTheme(rootCfg.Theme(false))
		ui.Themed(scopedCfg.Theme(false)).Children(func() {
			ui.Box().Style(
				style.Width(40),
				style.Height(40),
				Style(func(tk *Tokens) style.Attr {
					return style.Background(tk.BgContainer)
				}),
			)
		})
	}, 80, 80)

	pxAt := func() style.Color {
		c := tt.Image().RGBAAt(20, 20)
		return style.RGBA(c.R, c.G, c.B, float32(c.A)/255)
	}
	if got := pxAt(); got != scopedL.BgContainer {
		t.Fatalf("initial scoped pixel = %+v, want %+v", got, scopedL.BgContainer)
	}
	ctx.SetTheme(rootCfg.Theme(true))
	tt.Frame()
	if got := pxAt(); got != scopedL.BgContainer {
		t.Fatalf("after root SetTheme(dark), scoped pixel = %+v, want %+v", got, scopedL.BgContainer)
	}
}

func TestPrebuiltStyleDoesNotRetainDroppedContext(t *testing.T) {
	prebuilt := Style(func(tk *Tokens) style.Attr {
		return style.Background(tk.BgContainer)
	})
	var weakCtx weak.Pointer[ui.Context]
	func() {
		_ = ui.NewTester(func() {
			Apply()
			weakCtx = weak.Make(ui.Current())
			ui.Box().Style(style.Width(20), style.Height(20), prebuilt)
		}, 40, 40)
	}()
	runtime.GC()
	runtime.GC()
	if weakCtx.Value() != nil {
		t.Fatal("retained prebuilt Style kept *ui.Context alive after Tester was dropped")
	}
}
