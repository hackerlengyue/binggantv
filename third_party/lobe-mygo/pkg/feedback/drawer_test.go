package feedback

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func drawerTester(t *testing.T, open *ui.Signal[bool], p DrawerProps) *ui.Tester {
	t.Helper()
	return testkit.NewTester(t, testkit.Centered(func() {
		Drawer(open, p, func() { ui.Text("Body text") })
	}), 800, 600)
}

func TestDrawerSlidesInAtItsEdge(t *testing.T) {
	tk := theme.Light()
	open := ui.NewSignal(true)
	tt := drawerTester(t, open, DrawerProps{Title: "Settings"})
	settle(tt)
	panel, ok := tt.AccessByRole(ui.RoleDialog, "Settings")
	if !ok || panel.Bounds.X != 800-378 {
		t.Fatalf("panel at %+v (shown %v), want x %v", panel.Bounds, ok, 800-378)
	}
	if !tt.HasText("Settings") {
		t.Errorf("no title in %q", tt.Texts())
	}
	if body, _ := tt.Find("Body text"); body.Y < panel.Bounds.Y+40 {
		t.Errorf("body at %+v, want under the header", body)
	}
	if got, want := testkit.PixelAt(tt, 800, 10, 10), testkit.Over(tk.BgLayout, tk.BgMask); !testkit.Near(got, want) {
		t.Errorf("backdrop %+v, want BgMask %+v", got, want)
	}
	if got := testkit.PixelAt(tt, 800, 790, 300); !testkit.Near(got, tk.BgContainer) {
		t.Errorf("panel %+v, want BgContainer", got)
	}
	if edge := panelEdge(tt, 300); edge < 800-378-1 || edge > 800-378+2 {
		t.Errorf("panel starts at x %v, want %v", edge, 800-378)
	}
	open.Set(false)
	settle(tt)
	open.Set(true)
	tt.Frame()
	tt.Advance(30 * time.Millisecond)
	if edge := panelEdge(tt, 300); edge < 800-378+20 {
		t.Errorf("panel starts at x %v 30 ms into opening: want it still sliding in from the right", edge)
	}
}

func panelEdge(tt *ui.Tester, y float32) float32 {
	// Render the last frame once: PixelAt re-rasterizes the whole display list
	// on every call, which made this per-pixel scan time out under -race.
	img := tt.Image()
	scale := float32(img.Bounds().Dx()) / float32(800)
	bg := theme.Light().BgContainer
	for x := float32(0.5); x < 800; x++ {
		px := img.RGBAAt(int(x*scale), int(y*scale))
		if testkit.Near(s.RGB(px.R, px.G, px.B), bg) {
			return x
		}
	}
	return 800
}

func TestDrawerSlidesOutAndThenGoes(t *testing.T) {
	open := ui.NewSignal(true)
	tt := drawerTester(t, open, DrawerProps{Title: "Settings"})
	settle(tt)
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if open.Peek() {
		t.Fatal("Escape did not close the drawer")
	}
	tt.Advance(100 * time.Millisecond)
	if edge := panelEdge(tt, 300); edge < 800-378+10 || edge >= 800 {
		t.Errorf("panel starts at x %v 100 ms into closing: want it partway out", edge)
	}
	tt.Advance(time.Second)
	tt.Frame()
	if tt.HasText("Settings") {
		t.Error("drawer still built after its exit")
	}
}

func TestDrawerPlacementAndSize(t *testing.T) {
	open := ui.NewSignal(true)
	tt := drawerTester(t, open, DrawerProps{Title: "Filters", Placement: Left, Size: 300})
	settle(tt)
	panel, ok := tt.AccessByRole(ui.RoleDialog, "Filters")
	if !ok || panel.Bounds.X != 0 || panel.Bounds.W != 300 || panel.Bounds.H != 600 {
		t.Errorf("left drawer at %+v, want 300 wide at x 0, full height", panel.Bounds)
	}
	tt = drawerTester(t, open, DrawerProps{Title: "Terminal", Placement: Bottom})
	settle(tt)
	panel, ok = tt.AccessByRole(ui.RoleDialog, "Terminal")
	if !ok || panel.Bounds.Y != 600-378 || panel.Bounds.W != 800 || panel.Bounds.H != 378 {
		t.Errorf("bottom drawer at %+v, want a 378 DIP panel along the bottom", panel.Bounds)
	}
}

func TestDrawerClosesFromItsButtonAndBackdrop(t *testing.T) {
	for name, dismiss := range map[string]func(tt *ui.Tester){
		"close": func(tt *ui.Tester) {
			info, ok := tt.AccessByRole(ui.RoleButton, "Close")
			if !ok {
				t.Fatal("no Close button")
			}
			tt.ClickAt(ui.Point{X: info.Bounds.X + info.Bounds.W/2, Y: info.Bounds.Y + info.Bounds.H/2})
		},
		"backdrop": func(tt *ui.Tester) { tt.ClickAt(ui.Point{X: 100, Y: 300}) },
	} {
		open := ui.NewSignal(true)
		tt := drawerTester(t, open, DrawerProps{Title: "Settings"})
		settle(tt)
		dismiss(tt)
		tt.Advance(time.Second)
		if open.Peek() {
			t.Errorf("%s did not close the drawer", name)
		}
	}
}

func TestDrawerFooter(t *testing.T) {
	open := ui.NewSignal(true)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Drawer(open, DrawerProps{Title: "Settings", Footer: func() { ui.Text("Save changes") }}, func() {
			ui.Text("Body text")
		})
	}), 800, 600)
	settle(tt)
	f, ok := tt.Find("Save changes")
	if !ok || f.Y < 600-60 || f.X+f.W < 800-16-1 || f.X+f.W > 800-16+1 {
		t.Errorf("footer at %+v (shown %v), want at the bottom end of the panel", f, ok)
	}
}

func TestDrawerNoCloseButton(t *testing.T) {
	open := ui.NewSignal(true)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Drawer(open, DrawerProps{Title: "Settings", NoCloseButton: true}, func() { ui.Text("Body text") })
	}), 800, 600)
	settle(tt)
	if _, ok := tt.AccessByRole(ui.RoleButton, "Close"); ok {
		t.Error("NoCloseButton still shows a close button")
	}
	if !tt.HasText("Settings") {
		t.Errorf("texts %q, want the title", tt.Texts())
	}
}

func TestDrawerNamesItsDialog(t *testing.T) {
	open := ui.NewSignal(true)
	tt := drawerTester(t, open, DrawerProps{Title: "Settings"})
	settle(tt)
	if _, ok := tt.AccessByRole(ui.RoleDialog, "Settings"); !ok {
		t.Error("the drawer has no name")
	}
}
