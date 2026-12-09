package nav

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

var burgerItems = []display.ListItem{
	{Key: "home", Label: "Home", Icon: lucide.House()},
	{Key: "docs", Label: "Docs", Icon: lucide.BookOpen()},
	{Divider: true},
	{Key: "about", Label: "About"},
}

type burgerApp struct {
	open     *ui.Signal[bool]
	selected string
	p        BurgerProps
}

func newBurgerApp(open bool, p BurgerProps) *burgerApp {
	return &burgerApp{open: ui.NewSignal(open), p: p}
}

func burgerTester(t *testing.T, a *burgerApp) *ui.Tester {
	t.Helper()
	a.p.OnSelect = func(k string) { a.selected = k }
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Row().Style(s.Height(64), s.Padding(0, 12), s.Align(s.Center), s.Justify(s.End)).Children(func() {
			Burger(a.open, a.p)
		})
	}, 400, 700)
}

func settleBurger(tt *ui.Tester) {
	tt.Advance(time.Second)
	tt.Frame()
}

func burgerClick(t *testing.T, tt *ui.Tester, role ui.AccessRole, name string) {
	t.Helper()
	info, ok := tt.AccessByRole(role, name)
	if !ok {
		t.Fatalf("no %q", name)
	}
	tt.ClickAt(ui.Point{X: info.Bounds.X + info.Bounds.W/2, Y: info.Bounds.Y + info.Bounds.H/2})
	settleBurger(tt)
}

func TestBurgerOpensUnderTheHeaderAndSelects(t *testing.T) {
	a := newBurgerApp(false, BurgerProps{Items: burgerItems, Active: "home"})
	tt := burgerTester(t, a)
	settleBurger(tt)
	burgerClick(t, tt, ui.RoleButton, "Open menu")
	if !a.open.Peek() {
		t.Fatal("the toggle did not open the menu")
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "Close menu"); !ok {
		t.Error("the toggle does not turn into Close menu")
	}
	home, ok := tt.Find("Home")
	if !ok || home.Y < 64 {
		t.Fatalf("Home at %+v, want under the 64 DIP header", home)
	}
	burgerClick(t, tt, ui.RoleButton, "Docs")
	if a.selected != "docs" || a.open.Peek() {
		t.Errorf("selected %q, open %v: want docs and the menu closed", a.selected, a.open.Peek())
	}
}

func TestBurgerRows(t *testing.T) {
	tk := theme.Light()
	a := newBurgerApp(true, BurgerProps{Items: burgerItems, Active: "home"})
	tt := burgerTester(t, a)
	settleBurger(tt)
	home, _ := tt.AccessByRole(ui.RoleButton, "Home")
	docs, _ := tt.AccessByRole(ui.RoleButton, "Docs")
	if home.Bounds.H != 52 {
		t.Errorf("row height %v, want 52", home.Bounds.H)
	}
	if got := testkit.PixelAt(tt, 400, home.Bounds.X+home.Bounds.W-30, home.Bounds.Y+home.Bounds.H/2); !testkit.Near(got, tk.Text) {
		t.Errorf("current row %+v, want filled with the text color", got)
	}
	if got := testkit.PixelAt(tt, 400, docs.Bounds.X+docs.Bounds.W-30, docs.Bounds.Y+docs.Bounds.H/2); !testkit.Near(got, tk.BgContainer) {
		t.Errorf("other row %+v, want the drawer's background", got)
	}
	if got := testkit.PixelAt(tt, 400, home.Bounds.X+1, home.Bounds.Y+1); testkit.Near(got, tk.Text) {
		t.Error("the current row has square corners: want a pill")
	}
}

func TestBurgerFullscreen(t *testing.T) {
	a := newBurgerApp(true, BurgerProps{Items: burgerItems, Fullscreen: true})
	tt := burgerTester(t, a)
	settleBurger(tt)
	home, ok := tt.AccessByRole(ui.RoleButton, "Home")
	if !ok || home.Bounds.H < 48 {
		t.Fatalf("Home %+v, want a large row", home.Bounds)
	}
	if home.Bounds.Y < 64 {
		t.Errorf("Home at %v, want under the drawer's own 64 DIP header", home.Bounds.Y)
	}
	if _, ok := tt.AccessByRole(ui.RoleDialog, ""); !ok {
		t.Error("fullscreen burger does not expose RoleDialog")
	}
	closes := 0
	for _, n := range tt.AccessAll() {
		if n.Role == ui.RoleButton && n.Name == "Close menu" {
			closes++
		}
	}
	if closes != 1 {
		t.Errorf("%d Close menu buttons, want only the modal drawer's own Close menu button", closes)
	}
	about, _ := tt.AccessByRole(ui.RoleButton, "About")
	if gap := about.Bounds.Y - (home.Bounds.Y + home.Bounds.H*2); gap > 4 {
		t.Errorf("About sits %v below Docs: want the divider left out", gap)
	}
}

func TestBurgerFullscreenFooter(t *testing.T) {
	a := newBurgerApp(true, BurgerProps{Items: burgerItems, Fullscreen: true})
	a.p.Footer = func() { ui.Text("Sign in") }
	tt := burgerTester(t, a)
	settleBurger(tt)
	if r, ok := tt.Find("Sign in"); !ok || r.Y < 600 {
		t.Errorf("footer at %+v, want at the bottom", r)
	}
}

func TestBurgerClosesOnEscape(t *testing.T) {
	a := newBurgerApp(true, BurgerProps{Items: burgerItems})
	tt := burgerTester(t, a)
	settleBurger(tt)
	tt.Key(0, ui.KeyEscape)
	settleBurger(tt)
	if a.open.Peek() {
		t.Error("Escape left the menu open")
	}
	if _, ok := tt.Find("Home"); ok {
		t.Error("the rows stay after the menu closed")
	}
}

func TestBurgerRowsAlignToTheStart(t *testing.T) {
	for _, full := range []bool{false, true} {
		a := newBurgerApp(true, BurgerProps{Items: burgerItems, Fullscreen: full})
		tt := burgerTester(t, a)
		settleBurger(tt)
		row, _ := tt.AccessByRole(ui.RoleButton, "About")
		bg := theme.Light().BgContainer
		start := ui.Rect{X: row.Bounds.X + 8, Y: row.Bounds.Y + 4, W: 24, H: row.Bounds.H - 8}
		if got := testkit.Ink(tt, 400, start, bg); testkit.Near(got, bg) {
			t.Errorf("fullscreen %v: nothing at the row's start: want the label there", full)
		}
	}
}

func TestBurgerPanelClickKeepsOpenAndCloseButtonDismisses(t *testing.T) {
	for _, full := range []bool{false, true} {
		mode := "drawer"
		if full {
			mode = "fullscreen"
		}
		t.Run(mode, func(t *testing.T) {
			a := newBurgerApp(true, BurgerProps{Items: burgerItems, Active: "home", Fullscreen: full})
			a.p.OnSelect = func(k string) { a.selected = k }
			bgClicks := 0
			tt := testkit.NewTester(t, func() {
				theme.Apply()
				ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
					ui.Row().Style(s.Height(64), s.Padding(0, 12), s.Align(s.Center), s.Justify(s.End)).Children(func() {
						Burger(a.open, a.p)
					})
					ui.ButtonBase().Label("Underlying Page Action").
						Style(s.Width(s.Fill), s.Grow(1)).
						OnClick(func() { bgClicks++ })
				})
			}, 400, 700)
			settleBurger(tt)

			// Accessibility tree must contain zero unnamed ActionPress nodes when Burger is open.
			unnamedPress := 0
			for _, n := range tt.Access().Nodes {
				if n.Actions&1 != 0 && n.Label == "" {
					unnamedPress++
					t.Errorf("%s: found unnamed ActionPress node: role=%v bounds=%+v", mode, n.Role, n.Bounds)
				}
			}
			t.Logf("%s: unnamed ActionPress count = %d", mode, unnamedPress)

			// Clicking blank space inside the settled painted panel must keep the menu open
			// and must not click through to the underlying page button behind the panel.
			for _, pt := range []ui.Point{{X: 385, Y: 685}, {X: 200, Y: 400}} {
				tt.ClickAt(pt)
				settleBurger(tt)
				if !a.open.Peek() {
					t.Fatalf("%s: clicking blank space inside painted panel at %+v closed the menu", mode, pt)
				}
				if bgClicks != 0 {
					t.Fatalf("%s: clicking blank space at %+v clicked through to underlying page button (%d clicks)", mode, pt, bgClicks)
				}
				if _, ok := tt.Find("Home"); !ok {
					t.Fatalf("%s: rows disappeared after clicking blank space inside panel at %+v", mode, pt)
				}
			}

			// Escape dismisses cleanly.
			tt.Key(0, ui.KeyEscape)
			settleBurger(tt)
			if a.open.Peek() {
				t.Fatalf("%s: Escape did not dismiss the menu", mode)
			}

			// Re-open via toggle, then dismiss via the Close menu button (header toggle in drawer mode,
			// fullscreen Close menu button in fullscreen mode).
			burgerClick(t, tt, ui.RoleButton, "Open menu")
			if !a.open.Peek() {
				t.Fatalf("%s: Open menu toggle did not re-open the menu", mode)
			}
			burgerClick(t, tt, ui.RoleButton, "Close menu")
			if a.open.Peek() {
				t.Errorf("%s: Close menu button did not dismiss the menu", mode)
			}
		})
	}
}
