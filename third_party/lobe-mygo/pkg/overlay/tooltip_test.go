package overlay

import (
	"runtime"
	"testing"
	"time"
	"weak"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func tooltipTester(t *testing.T, text string, p TooltipProps) *ui.Tester {
	t.Helper()
	return testkit.NewTester(t, testkit.Centered(func() {
		anchor := ui.Box().Style(s.Width(80), s.Height(32), s.Background(s.RGB(200, 200, 200)))
		Tooltip(anchor, text, p)
	}), 400, 300)
}

func hoverAnchor(tt *ui.Tester) {
	tt.MoveTo(ui.Point{X: 200, Y: 150})
	tt.Advance(time.Second)
}

func TestTooltipShowsOnTheSideAsked(t *testing.T) {
	anchorTop, anchorBottom := float32(150-16), float32(150+16)
	for _, c := range []struct {
		placement Placement
		check     func(r ui.Rect) bool
	}{
		{Top, func(r ui.Rect) bool { return r.Y+r.H < anchorTop-6 && r.Y+r.H > anchorTop-20 }},
		{Bottom, func(r ui.Rect) bool { return r.Y > anchorBottom+6 && r.Y < anchorBottom+20 }},
		{Left, func(r ui.Rect) bool { return r.X+r.W < 200-40-6 && r.Y < 150 && r.Y+r.H > 150 }},
		{Right, func(r ui.Rect) bool { return r.X > 200+40+6 && r.Y < 150 && r.Y+r.H > 150 }},
	} {
		tt := tooltipTester(t, "Copy link", TooltipProps{Placement: c.placement})
		if _, shown := tt.Find("Copy link"); shown {
			t.Fatalf("placement %v: tip shows before the pointer rests on the anchor", c.placement)
		}
		hoverAnchor(tt)
		r, ok := tt.Find("Copy link")
		if !ok {
			t.Fatalf("placement %v: no tip after hovering", c.placement)
		}
		if !c.check(r) {
			t.Errorf("placement %v: tip text at %+v", c.placement, r)
		}
	}
}

func TestTooltipUsesElevatedSurfaceAndHotkey(t *testing.T) {
	tk := theme.Light()
	tt := tooltipTester(t, "Search", TooltipProps{Hotkey: "mod+k"})
	hoverAnchor(tt)
	text, ok := tt.Find("Search")
	if !ok {
		t.Fatal("no tip text")
	}
	key, ok := tt.Find("K")
	if !ok {
		t.Fatalf("no hotkey in the tip: %q", tt.Texts())
	}
	if key.X <= text.X+text.W || key.Y > text.Y+text.H || key.Y+key.H < text.Y {
		t.Errorf("hotkey at %+v, want after the text %+v on its line", key, text)
	}
	if got := testkit.PixelAt(tt, 400, key.X+key.W+3, key.Y+key.H/2); !testkit.Near(got, testkit.Over(tk.BgElevated, tk.FillTertiary)) {
		t.Errorf("hotkey cap %+v, want FillTertiary on the tip", got)
	}
	if got := testkit.PixelAt(tt, 400, text.X-4, text.Y+text.H/2); !testkit.Near(got, tk.BgElevated) {
		t.Errorf("tip padding = %+v, want BgElevated %+v", got, tk.BgElevated)
	}
	if text.H > 18 {
		t.Errorf("tip text is %v tall, want the small font size", text.H)
	}
}

func TestTooltipFadesOutAfterThePointerLeaves(t *testing.T) {
	tt := tooltipTester(t, "Copy link", TooltipProps{})
	hoverAnchor(tt)
	r, _ := tt.Find("Copy link")
	x, y := r.X-4, r.Y+r.H/2
	bg := testkit.PixelAt(tt, 400, 5, 5)
	tt.MoveTo(ui.Point{X: 5, Y: 5})
	tt.Advance(30 * time.Millisecond)
	if got := testkit.PixelAt(tt, 400, x, y); testkit.Near(got, bg) {
		t.Errorf("tip gone at once, want it fading out")
	}
	tt.Advance(time.Second)
	if got := testkit.PixelAt(tt, 400, x, y); !testkit.Near(got, bg) {
		t.Errorf("tip still painted %+v after its exit, want background %+v", got, bg)
	}
}

func TestTooltipMovingToAnotherAnchorKeepsTheTextOnItsLines(t *testing.T) {
	const long = "Anyone with the link can view this page"
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ui.Row().Style(s.Gap(12)).Children(func() {
			save := ui.Box().Style(s.Width(60), s.Height(32), s.Background(s.RGB(200, 200, 200)))
			Tooltip(save, "Save", TooltipProps{})
			share := ui.Box().Style(s.Width(60), s.Height(32), s.Background(s.RGB(200, 200, 200)))
			Tooltip(share, long, TooltipProps{})
		})
	}), 600, 300)
	tt.MoveTo(ui.Point{X: 300 - 36, Y: 150})
	tt.Advance(time.Second)
	if !tt.HasText("Save") {
		t.Fatal("no first tip")
	}
	tt.MoveTo(ui.Point{X: 300 + 36, Y: 150})
	for i := 0; i < 6; i++ {
		tt.Advance(16 * time.Millisecond)
		r, ok := tt.Find(long)
		if !ok {
			t.Fatalf("frame %d: second tip not shown at once on a warm move", i)
		}
		if r.H > 18 {
			t.Fatalf("frame %d: second tip text wraps to %v DIPs tall while moving, want one line", i, r.H)
		}
	}
}

func TestTooltipOnTextInsideButtonDoesNotBlockClick(t *testing.T) {
	clicks := 0
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ui.ButtonBase().Style(s.Padding(8, 16)).OnClick(func() { clicks++ }).Children(func() {
			lbl := ui.Text("Save")
			Tooltip(lbl, "Save file", TooltipProps{})
		})
	}), 400, 300)
	if err := tt.Click("Save"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if clicks != 1 {
		t.Fatalf("clicks = %d, want 1", clicks)
	}
}

func TestTooltipKeyboardDismissAndSingleTipPerWindow(t *testing.T) {
	firstClicks := 0
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ui.Row().Style(s.Gap(16)).Children(func() {
			b1 := ui.ButtonBase().Style(s.Padding(6, 12)).OnClick(func() { firstClicks++ }).Children(func() {
				ui.Text("First")
			})
			Tooltip(b1, "First tip", TooltipProps{})
			b2 := ui.ButtonBase().Style(s.Padding(6, 12)).Children(func() {
				ui.Text("Second")
			})
			Tooltip(b2, "Second tip", TooltipProps{})
		})
	}), 400, 300)
	// Tab to First: tip shows; press Enter: action runs and tip hides.
	tt.Key(0, ui.KeyTab)
	tt.Advance(time.Second)
	if !tt.HasText("First tip") {
		t.Fatalf("expected First tip on Tab focus, texts=%q", tt.Texts())
	}
	tt.Key(0, ui.KeyEnter)
	tt.Advance(time.Second)
	if firstClicks != 1 {
		t.Fatalf("firstClicks = %d, want 1", firstClicks)
	}
	if tt.HasText("First tip") {
		t.Fatalf("First tip still visible after Enter activation, texts=%q", tt.Texts())
	}
	// Tab to Second: Second tip shows; hover First while Second keeps focus: only First tip shows.
	tt.Key(0, ui.KeyTab)
	tt.Advance(time.Second)
	if !tt.HasText("Second tip") {
		t.Fatalf("expected Second tip on Tab focus, texts=%q", tt.Texts())
	}
	firstRect, ok := tt.Find("First")
	if !ok {
		t.Fatal("First button not found")
	}
	tt.MoveTo(ui.Point{X: firstRect.X + firstRect.W/2, Y: firstRect.Y + firstRect.H/2})
	tt.Advance(time.Second)
	if !tt.HasText("First tip") {
		t.Fatalf("expected First tip after hovering First, texts=%q", tt.Texts())
	}
	if tt.HasText("Second tip") {
		t.Fatalf("both tips visible simultaneously, texts=%q", tt.Texts())
	}
}

func TestTooltipEmptyTextTransitions(t *testing.T) {
	text := ui.NewSignal("")
	tt := testkit.NewTester(t, testkit.Centered(func() {
		anchor := ui.Box().Style(s.Width(80), s.Height(32), s.Background(s.RGB(200, 200, 200)))
		Tooltip(anchor, text, TooltipProps{Hotkey: "mod+k"})
	}), 400, 300)
	hoverAnchor(tt)
	if tt.HasText("K") {
		t.Fatalf("tip shown while text is empty: %q", tt.Texts())
	}
	text.Set("Loaded")
	tt.Advance(time.Second)
	if !tt.HasText("Loaded") || !tt.HasText("K") {
		t.Fatalf("tip did not appear when text became non-empty: %q", tt.Texts())
	}
	text.Set("")
	tt.Advance(time.Second)
	if tt.HasText("Loaded") || tt.HasText("K") {
		t.Fatalf("tip or hotkey remained visible after text cleared: %q", tt.Texts())
	}
}

func TestTooltipRespectsScopedThemeDelay(t *testing.T) {
	scoped := *ui.LightTheme()
	scoped.TooltipDelay = 2 * time.Second
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ui.Themed(&scoped).Children(func() {
			anchor := ui.Box().Style(s.Width(80), s.Height(32), s.Background(s.RGB(200, 200, 200)))
			Tooltip(anchor, "Slow tip", TooltipProps{})
		})
	}), 400, 300)
	tt.MoveTo(ui.Point{X: 200, Y: 150})
	tt.Advance(time.Second)
	if tt.HasText("Slow tip") {
		t.Fatal("tip appeared after 1s despite scoped 2s TooltipDelay")
	}
	tt.Advance(1200 * time.Millisecond)
	if !tt.HasText("Slow tip") {
		t.Fatal("tip did not appear after scoped 2s TooltipDelay elapsed")
	}
}

func TestTooltipDismissedByClickReappearsOnPointerReentry(t *testing.T) {
	tt := testkit.NewTester(t, testkit.Centered(func() {
		b := ui.ButtonBase().Style(s.Padding(6, 12)).Children(func() { ui.Text("Save") })
		Tooltip(b, "Save tip", TooltipProps{})
	}), 400, 300)
	tt.Key(0, ui.KeyTab)
	tt.Advance(time.Second)
	if !tt.HasText("Save tip") {
		t.Fatal("tip did not show on focus")
	}
	if err := tt.Click("Save"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	if tt.HasText("Save tip") {
		t.Fatal("tip did not dismiss on click")
	}
	tt.MoveTo(ui.Point{X: 5, Y: 5})
	tt.Frame()
	r, _ := tt.Find("Save")
	tt.MoveTo(ui.Point{X: r.X + r.W/2, Y: r.Y + r.H/2})
	tt.Advance(time.Second)
	if !tt.HasText("Save tip") {
		t.Fatal("dismissed tip stayed hidden on pointer re-entry")
	}
}

func TestTooltipScopedDelaySurvivesWindowDarkSwitch(t *testing.T) {
	scoped := *ui.LightTheme()
	scoped.TooltipDelay = 2 * time.Second
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ui.Themed(&scoped).Children(func() {
			anchor := ui.Box().Style(s.Width(80), s.Height(32), s.Background(s.RGB(200, 200, 200)))
			Tooltip(anchor, "Slow scoped", TooltipProps{})
		})
	}), 400, 300)
	tt.SetDark(true)
	tt.Frame()
	tt.MoveTo(ui.Point{X: 200, Y: 150})
	tt.Advance(time.Second)
	if tt.HasText("Slow scoped") {
		t.Fatal("scoped 2s delay lost after SetDark(true)")
	}
	tt.Advance(1200 * time.Millisecond)
	if !tt.HasText("Slow scoped") {
		t.Fatal("tip did not appear after 2s scoped delay")
	}
}

// tooltipConfig makes a Config whose TooltipDelay is delay in both themes.
func tooltipConfig(delay time.Duration) *theme.Config {
	cfg := theme.NewConfig(*theme.Light(), *theme.Dark())
	cfg.Theme(false).TooltipDelay = delay
	cfg.Theme(true).TooltipDelay = delay
	return cfg
}

// tooltipInColumn shows the tip on an anchor centered in the window.
func tooltipInColumn(text string) func() {
	return func() {
		ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Justify(s.Center), s.Align(s.Center)).Children(func() {
			anchor := ui.Box().Style(s.Width(80), s.Height(32), s.Background(s.RGB(200, 200, 200)))
			Tooltip(anchor, text, TooltipProps{})
		})
	}
}

// scopeFills makes a Scope's column fill the window, so what it holds can
// center in it.
func scopeFills(e ui.Element) ui.Element { return e.Style(s.Width(s.Fill), s.Height(s.Fill)) }

func TestTooltipDelayFollowsWindowRoundTrip(t *testing.T) {
	// The light theme keeps MyGo's 600 ms default; the dark one asks for 2 s.
	light, dark := *theme.Light(), *theme.Dark()
	cfg := theme.NewConfig(light, dark)
	cfg.Theme(true).TooltipDelay = 2 * time.Second
	tt := testkit.NewTester(t, func() {
		cfg.Apply()
		tooltipInColumn("Round trip")()
	}, 400, 300)
	tt.SetDark(true)
	tt.SetDark(false)
	tt.MoveTo(ui.Point{X: 200, Y: 150})
	tt.Advance(900 * time.Millisecond)
	if !tt.HasText("Round trip") {
		t.Fatalf("tip did not appear within the light theme's 600ms delay after Light -> Dark -> Light: %q", tt.Texts())
	}
}

func TestTooltipDelayFollowsScopeSwitches(t *testing.T) {
	slow := tooltipConfig(2 * time.Second)
	fast := tooltipConfig(150 * time.Millisecond)
	picked := ui.NewSignal(false)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		scopeFills(theme.Scope(func() *ui.Theme {
			if picked.Get() {
				return fast.Theme(false)
			}
			return slow.Theme(false)
		})).Children(tooltipInColumn("Scope tip"))
	}, 400, 300)
	// The scope flips after the tooltip mounted in the slow theme.
	picked.Set(true)
	tt.Frame()
	tt.MoveTo(ui.Point{X: 200, Y: 150})
	tt.Advance(300 * time.Millisecond)
	if !tt.HasText("Scope tip") {
		t.Fatalf("tip did not appear within the switched-to 150ms delay: %q", tt.Texts())
	}
}

func TestTooltipDelayReschedulesWhenScopeChangesMidHover(t *testing.T) {
	t.Run("shorten 2s to immediate after 250ms", func(t *testing.T) {
		slow := tooltipConfig(2 * time.Second)
		instant := tooltipConfig(-1)
		picked := ui.NewSignal(false)
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			scopeFills(theme.Scope(func() *ui.Theme {
				if picked.Get() {
					return instant.Theme(false)
				}
				return slow.Theme(false)
			})).Children(tooltipInColumn("Instant tip"))
		}, 400, 300)
		tt.MoveTo(ui.Point{X: 200, Y: 150})
		tt.Advance(250 * time.Millisecond)
		if tt.HasText("Instant tip") {
			t.Fatal("tip appeared after 250ms despite 2s delay")
		}
		picked.Set(true)
		tt.Advance(16 * time.Millisecond)
		if !tt.HasText("Instant tip") {
			t.Fatalf("tip did not appear immediately after mid-hover switch to immediate delay: %q", tt.Texts())
		}
	})

	t.Run("shorten 2s to 400ms after 250ms", func(t *testing.T) {
		slow := tooltipConfig(2 * time.Second)
		shorter := tooltipConfig(400 * time.Millisecond)
		picked := ui.NewSignal(false)
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			scopeFills(theme.Scope(func() *ui.Theme {
				if picked.Get() {
					return shorter.Theme(false)
				}
				return slow.Theme(false)
			})).Children(tooltipInColumn("Shorter tip"))
		}, 400, 300)
		tt.MoveTo(ui.Point{X: 200, Y: 150})
		tt.Advance(250 * time.Millisecond)
		if tt.HasText("Shorter tip") {
			t.Fatal("tip appeared after 250ms despite 2s delay")
		}
		picked.Set(true)
		tt.Advance(100 * time.Millisecond) // total 350ms < 400ms
		if tt.HasText("Shorter tip") {
			t.Fatal("tip appeared after 350ms despite switched 400ms delay")
		}
		tt.Advance(100 * time.Millisecond) // total 450ms > 400ms
		if !tt.HasText("Shorter tip") {
			t.Fatalf("tip did not appear after switched 400ms delay elapsed: %q", tt.Texts())
		}
	})

	t.Run("lengthen 200ms to 2s after 100ms", func(t *testing.T) {
		fast := tooltipConfig(200 * time.Millisecond)
		slow := tooltipConfig(2 * time.Second)
		picked := ui.NewSignal(false)
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			scopeFills(theme.Scope(func() *ui.Theme {
				if picked.Get() {
					return slow.Theme(false)
				}
				return fast.Theme(false)
			})).Children(tooltipInColumn("Longer tip"))
		}, 400, 300)
		tt.MoveTo(ui.Point{X: 200, Y: 150})
		tt.Advance(100 * time.Millisecond)
		if tt.HasText("Longer tip") {
			t.Fatal("tip appeared after 100ms despite 200ms delay")
		}
		picked.Set(true)
		tt.Advance(200 * time.Millisecond) // total 300ms > old 200ms
		if tt.HasText("Longer tip") {
			t.Fatal("tip popped early at old 200ms delay after mid-hover switch to 2s")
		}
		tt.Advance(1600 * time.Millisecond) // total 1900ms < 2s
		if tt.HasText("Longer tip") {
			t.Fatal("tip appeared at 1900ms despite switched 2s delay")
		}
		tt.Advance(200 * time.Millisecond) // total 2100ms > 2s
		if !tt.HasText("Longer tip") {
			t.Fatalf("tip did not appear after switched 2s delay elapsed: %q", tt.Texts())
		}
	})
}

func TestTooltipDelayKinds(t *testing.T) {
	for _, c := range []struct {
		name  string
		delay time.Duration
		want  time.Duration
	}{
		{"zero means MyGo's 600ms", 0, 600 * time.Millisecond},
		{"negative shows at once", -1, 0},
		{"positive is exact", 300 * time.Millisecond, 300 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := tooltipConfig(c.delay)
			tt := testkit.NewTester(t, func() {
				theme.Apply()
				scopeFills(theme.Scope(cfg.Theme(false))).Children(tooltipInColumn("Delay tip"))
			}, 400, 300)
			tt.MoveTo(ui.Point{X: 200, Y: 150})
			if c.want == 0 {
				tt.Advance(16 * time.Millisecond)
			} else {
				tt.Advance(c.want / 2)
				if tt.HasText("Delay tip") {
					t.Fatalf("tip appeared within %v of its %v delay", c.want/2, c.want)
				}
				tt.Advance(c.want/2 + 150*time.Millisecond)
			}
			if !tt.HasText("Delay tip") {
				t.Fatalf("tip did not appear after its %v delay: %q", c.want, tt.Texts())
			}
		})
	}
}

func TestTooltipWindowStateReleasedWithItsWindow(t *testing.T) {
	var ctxWeak weak.Pointer[ui.Context]
	func() {
		// A raw Tester: testkit.NewTester's cleanup holds the Tester until the
		// test ends, which would keep the window alive.
		tt := ui.NewTester(func() {
			theme.Apply()
			ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Justify(s.Center), s.Align(s.Center)).Children(func() {
				ctxWeak = weak.Make(ui.Current())
				anchor := ui.Box().Style(s.Width(80), s.Height(32), s.Background(s.RGB(200, 200, 200)))
				Tooltip(anchor, "Gone soon", TooltipProps{})
			})
		}, 400, 300)
		tt.MoveTo(ui.Point{X: 200, Y: 150})
		tt.Advance(time.Second)
		if !tt.HasText("Gone soon") {
			t.Fatalf("the tip did not show: %q", tt.Texts())
		}
	}()
	runtime.GC()
	runtime.GC()
	if ctxWeak.Value() != nil {
		t.Fatal("a *ui.Context outlived its dropped window while its tip was active")
	}
}
