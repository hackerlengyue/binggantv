package layout

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func panelTester(t *testing.T, size *ui.Signal[float32], expanded *ui.Signal[bool], p DraggablePanelProps) *ui.Tester {
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Row().Style(s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Stretch)).Children(func() {
			main := func() { ui.Text("main").Style(s.Grow(1)) }
			if p.Placement == Left {
				DraggablePanel(size, expanded, p, func() { ui.Text("panel") })
				main()
				return
			}
			main()
			DraggablePanel(size, expanded, p, func() { ui.Text("panel") })
		})
	}, 800, 300)
}

func drag(tt *ui.Tester, x0, x1, y float32) {
	tt.Press(ui.Point{X: x0, Y: y}, 0)
	for i := 1; i <= 10; i++ {
		tt.MoveTo(ui.Point{X: x0 + (x1-x0)*float32(i)/10, Y: y})
		tt.Advance(16 * time.Millisecond)
	}
	tt.Release(ui.Point{X: x1, Y: y})
	tt.Advance(time.Second)
}

func TestDraggablePanelTakesItsSizeAtItsEdge(t *testing.T) {
	size, expanded := ui.NewSignal(float32(280)), ui.NewSignal(true)
	tt := panelTester(t, size, expanded, DraggablePanelProps{})
	tt.Frame()
	r, ok := tt.Find("panel")
	if !ok || r.X != 800-280 {
		t.Errorf("panel content at %+v (shown %v), want x 520", r, ok)
	}
}

func TestDraggablePanelResizesFromItsInnerEdge(t *testing.T) {
	size, expanded := ui.NewSignal(float32(280)), ui.NewSignal(true)
	tt := panelTester(t, size, expanded, DraggablePanelProps{})
	tt.Frame()
	drag(tt, 520, 420, 60)
	if size.Peek() < 379 || size.Peek() > 381 {
		t.Errorf("dragging the right panel's edge 100 DIPs left: size %v, want 380", size.Peek())
	}
	if r, _ := tt.Find("panel"); r.X < 419 || r.X > 421 {
		t.Errorf("panel content at x %v, want 420", r.X)
	}

	size, expanded = ui.NewSignal(float32(280)), ui.NewSignal(true)
	tt = panelTester(t, size, expanded, DraggablePanelProps{Placement: Left})
	tt.Frame()
	drag(tt, 280, 330, 60)
	if size.Peek() < 329 || size.Peek() > 331 {
		t.Errorf("dragging the left panel's edge 50 DIPs right: size %v, want 330", size.Peek())
	}
}

func TestDraggablePanelKeepsBetweenMinAndMax(t *testing.T) {
	size, expanded := ui.NewSignal(float32(280)), ui.NewSignal(true)
	tt := panelTester(t, size, expanded, DraggablePanelProps{MinSize: 200, MaxSize: 360})
	tt.Frame()
	drag(tt, 520, 300, 60)
	if size.Peek() != 360 {
		t.Errorf("past the max: size %v, want 360", size.Peek())
	}
	drag(tt, 440, 700, 60)
	if size.Peek() != 200 {
		t.Errorf("past the min: size %v, want 200", size.Peek())
	}
}

func TestDraggablePanelCollapsesWhenDraggedBelowItsThreshold(t *testing.T) {
	size, expanded := ui.NewSignal(float32(280)), ui.NewSignal(true)
	tt := panelTester(t, size, expanded, DraggablePanelProps{CollapseThreshold: 120})
	tt.Frame()
	drag(tt, 520, 760, 60)
	if expanded.Peek() {
		t.Fatal("dragged to 40 DIPs under a 120 threshold: still expanded")
	}
	if size.Peek() != 280 {
		t.Errorf("collapsed panel keeps size %v, want 280 to reopen at", size.Peek())
	}
	if tt.HasText("panel") {
		if r, _ := tt.Find("panel"); r.X < 800 {
			t.Errorf("collapsed panel content still shows at x %v", r.X)
		}
	}
}

func TestDraggablePanelToggleCollapsesAndExpands(t *testing.T) {
	size, expanded := ui.NewSignal(float32(280)), ui.NewSignal(true)
	tt := panelTester(t, size, expanded, DraggablePanelProps{})
	tt.Frame()
	tt.MoveTo(ui.Point{X: 600, Y: 150})
	tt.Advance(time.Second)
	collapse, ok := tt.AccessByRole(ui.RoleButton, "Collapse panel")
	if !ok {
		t.Fatal("no Collapse panel button")
	}
	if b := collapse.Bounds; b.X+b.W/2 < 519 || b.X+b.W/2 > 521 {
		t.Errorf("toggle centered at x %v, want on the seam at 520", b.X+b.W/2)
	}
	tt.ClickAt(ui.Point{X: collapse.Bounds.X + collapse.Bounds.W/2, Y: collapse.Bounds.Y + collapse.Bounds.H/2})
	tt.Advance(time.Second)
	if expanded.Peek() {
		t.Fatal("toggle did not collapse the panel")
	}
	expand, ok := tt.AccessByRole(ui.RoleButton, "Expand panel")
	if !ok {
		t.Fatal("collapsed panel offers no Expand panel button")
	}
	tt.ClickAt(ui.Point{X: expand.Bounds.X + expand.Bounds.W/2, Y: expand.Bounds.Y + expand.Bounds.H/2})
	tt.Advance(time.Second)
	if !expanded.Peek() {
		t.Fatal("toggle did not expand the panel")
	}
	if r, _ := tt.Find("panel"); r.X != 520 {
		t.Errorf("reopened panel content at x %v, want 520", r.X)
	}
}

func TestDraggablePanelSeamLightsWhileResizing(t *testing.T) {
	tk := theme.Light()
	size, expanded := ui.NewSignal(float32(280)), ui.NewSignal(true)
	tt := panelTester(t, size, expanded, DraggablePanelProps{})
	tt.Frame()
	if got, want := testkit.PixelAt(tt, 800, 520.5, 40), testkit.Over(tk.BgLayout, tk.BorderSecondary); !testkit.Near(got, want) {
		t.Errorf("idle seam = %+v, want BorderSecondary %+v", got, want)
	}
	tt.Press(ui.Point{X: 520, Y: 40}, 0)
	tt.MoveTo(ui.Point{X: 515, Y: 40})
	tt.Advance(time.Second)
	if got := testkit.PixelAt(tt, 800, 515.5, 40); !testkit.Near(got, tk.Primary) {
		t.Errorf("seam while resizing = %+v, want Primary %+v", got, tk.Primary)
	}
	tt.Release(ui.Point{X: 515, Y: 40})
}

func TestDraggablePanelContentKeepsItsWidthWhileCollapsing(t *testing.T) {
	size, expanded := ui.NewSignal(float32(280)), ui.NewSignal(true)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		probe := ui.NewSignal(float32(0))
		ui.Row().Style(s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Stretch)).Children(func() {
			ui.Text("main").Style(s.Grow(1))
			DraggablePanel(size, expanded, DraggablePanelProps{}, func() {
				body := ui.Box().Style(s.Height(40), s.AlignSelf(s.Stretch)).Label("body").Role(ui.RoleGroup)
				w := body.Size()
				ui.Watch(func() float32 { return w.Get().Width }, func(v, _ float32) { probe.Set(v) })
			})
			ui.Textf("%.0f", probe)
		})
	}, 800, 300)
	tt.Frame()
	expanded.Set(false)
	tt.Frame()
	tt.Advance(100 * time.Millisecond)
	tt.Frame()
	if !tt.HasText("280") {
		t.Errorf("content texts %q mid-collapse, want the body 280 wide sliding out", tt.Texts())
	}
}

func TestDraggablePanelContentStartsAtTheTop(t *testing.T) {
	for _, placement := range []Placement{Right, Left} {
		size, expanded := ui.NewSignal(float32(280)), ui.NewSignal(true)
		tt := panelTester(t, size, expanded, DraggablePanelProps{Placement: placement})
		tt.Frame()
		if r, _ := tt.Find("panel"); r.Y > 1 {
			t.Errorf("placement %v: content at y %v, want at the top", placement, r.Y)
		}
	}
}

func TestDraggablePanelToggleHidesAfterAClickOnceThePointerLeaves(t *testing.T) {
	tk := theme.Light()
	size, expanded := ui.NewSignal(float32(280)), ui.NewSignal(true)
	tt := panelTester(t, size, expanded, DraggablePanelProps{})
	tt.Frame()
	tt.MoveTo(ui.Point{X: 600, Y: 150})
	tt.Advance(time.Second)
	collapse, _ := tt.AccessByRole(ui.RoleButton, "Collapse panel")
	tt.ClickAt(ui.Point{X: collapse.Bounds.X + collapse.Bounds.W/2, Y: collapse.Bounds.Y + collapse.Bounds.H/2})
	tt.Advance(time.Second)
	expand, _ := tt.AccessByRole(ui.RoleButton, "Expand panel")
	tt.ClickAt(ui.Point{X: expand.Bounds.X + expand.Bounds.W/2, Y: expand.Bounds.Y + expand.Bounds.H/2})
	tt.Advance(time.Second)
	tt.MoveTo(ui.Point{X: 200, Y: 150})
	tt.Advance(time.Second)
	tt.Frame()
	if got := testkit.PixelAt(tt, 800, 515, 150); !testkit.Near(got, tk.BgLayout) {
		t.Errorf("toggle %+v after the click and the pointer left: want hidden", got)
	}
}

func TestDraggablePanelToggleShowsOnKeyboardFocus(t *testing.T) {
	tk := theme.Light()
	size, expanded := ui.NewSignal(float32(280)), ui.NewSignal(true)
	tt := panelTester(t, size, expanded, DraggablePanelProps{})
	tt.MoveTo(ui.Point{X: 200, Y: 150})
	tt.Advance(time.Second)
	for range 4 {
		if tt.Focused("Collapse panel") {
			break
		}
		tt.Key(0, ui.KeyTab)
	}
	tt.Advance(time.Second)
	tt.Frame()
	if !tt.Focused("Collapse panel") {
		t.Fatal("Tab never reached the toggle")
	}
	if got := testkit.PixelAt(tt, 800, 515, 150); testkit.Near(got, tk.BgLayout) {
		t.Error("toggle hidden while focused from the keyboard")
	}
}

func TestDraggablePanelNoBorderHidesTheSeamUntilHovered(t *testing.T) {
	tk := theme.Light()
	size, expanded := ui.NewSignal(float32(280)), ui.NewSignal(true)
	tt := panelTester(t, size, expanded, DraggablePanelProps{NoBorder: true})
	tt.Frame()
	if got := testkit.PixelAt(tt, 800, 520.5, 40); !testkit.Near(got, tk.BgLayout) {
		t.Errorf("idle seam = %+v, want nothing drawn over %+v", got, tk.BgLayout)
	}
	tt.Press(ui.Point{X: 520, Y: 40}, 0)
	tt.MoveTo(ui.Point{X: 515, Y: 40})
	tt.Advance(time.Second)
	if got := testkit.PixelAt(tt, 800, 515.5, 40); !testkit.Near(got, tk.Primary) {
		t.Errorf("seam while resizing = %+v, want Primary %+v", got, tk.Primary)
	}
	tt.Release(ui.Point{X: 515, Y: 40})
}
