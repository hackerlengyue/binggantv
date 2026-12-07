package layout

import (
	"fmt"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type sideNavState struct {
	width    *ui.Signal[float32]
	expanded *ui.Signal[bool]
	p        DraggableSideNavProps
	chrome   bool
}

func newSideNav(width float32, expanded bool) *sideNavState {
	return &sideNavState{width: ui.NewSignal(width), expanded: ui.NewSignal(expanded)}
}

func dsnTester(t *testing.T, st *sideNavState) *ui.Tester {
	return testkit.NewTester(t, func() {
		theme.Apply()
		if st.chrome {
			st.p.Header = func(SideNavState) { ui.Text("Head") }
			st.p.Footer = func(SideNavState) { ui.Text("Foot") }
		}
		ui.Row().Style(s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Stretch)).Children(func() {
			nav := func() {
				DraggableSideNav(st.width, st.expanded, st.p, func(nav SideNavState) {
					ui.Show(nav.Expanded, func() { ui.Text("Wide body") }, func() { ui.Text("Slim") })
				}).Label("sidenav")
			}
			main := func() { ui.Box().Style(s.Grow(1)) }
			if st.p.Right {
				main()
				nav()
				return
			}
			nav()
			main()
		})
	}, 800, 400)
}

func navWidth(t *testing.T, tt *ui.Tester) float32 {
	t.Helper()
	info, ok := tt.AccessNamed("sidenav")
	if !ok {
		t.Fatal("no side nav")
	}
	return info.Bounds.W
}

func TestDraggableSideNavSizes(t *testing.T) {
	sn := newSideNav(0, true)
	tt := dsnTester(t, sn)
	if w := navWidth(t, tt); w != 280 {
		t.Errorf("expanded width %v, want 280 by default", w)
	}
	if !tt.HasText("Wide body") {
		t.Error("expanded body not built with expanded true")
	}
	sn = newSideNav(300, false)
	tt = dsnTester(t, sn)
	if w := navWidth(t, tt); w != 64 {
		t.Errorf("collapsed width %v, want the 64 DIP minimum", w)
	}
	if !tt.HasText("Slim") {
		t.Error("collapsed body not built with expanded false")
	}
	sn = newSideNav(300, false)
	sn.p.MinWidth = 80
	tt = dsnTester(t, sn)
	if w := navWidth(t, tt); w != 80 {
		t.Errorf("collapsed width %v, want MinWidth 80", w)
	}
}

func TestDraggableSideNavHeaderFooterAndChrome(t *testing.T) {
	tk := theme.Light()
	nav := newSideNav(0, true)
	nav.chrome = true
	tt := dsnTester(t, nav)
	head, _ := tt.Find("Head")
	body, _ := tt.Find("Wide body")
	foot, ok := tt.Find("Foot")
	if head.Y != 0 || body.Y < head.Y+head.H {
		t.Errorf("head %+v, body %+v: want the header first", head, body)
	}
	if !ok || foot.Y+foot.H != 400 {
		t.Errorf("footer %+v, want at the bottom", foot)
	}
	if got := testkit.PixelAt(tt, 800, 279.5, 200); !testkit.Near(got, testkit.Over(tk.BgLayout, tk.BorderSecondary)) {
		t.Errorf("inner edge %+v, want the border", got)
	}
	if got := testkit.PixelAt(tt, 800, 200, 300); !testkit.Near(got, tk.BgLayout) {
		t.Errorf("side nav %+v, want the layout background", got)
	}

	tint := s.RGB(30, 90, 200)
	nav = newSideNav(0, true)
	nav.p = DraggableSideNavProps{NoBorder: true, Background: tint}
	tt = dsnTester(t, nav)
	if got := testkit.PixelAt(tt, 800, 279.5, 200); !testkit.Near(got, tint) {
		t.Errorf("inner edge with NoBorder %+v, want the background", got)
	}
}

func TestDraggableSideNavHandleCollapsesThenSwapsBodyLate(t *testing.T) {
	sn := newSideNav(280, true)
	tt := dsnTester(t, sn)
	tt.MoveTo(ui.Point{X: 100, Y: 200})
	tt.Advance(time.Second)
	h, ok := tt.AccessByRole(ui.RoleButton, "Collapse side nav")
	if !ok {
		t.Fatal("no Collapse side nav handle")
	}
	if h.Bounds.W != 16 || h.Bounds.H != 54 || h.Bounds.X < 279 || h.Bounds.X > 280 {
		t.Errorf("handle %+v, want 16 × 54 outside the inner edge", h.Bounds)
	}
	tt.ClickAt(ui.Point{X: h.Bounds.X + 8, Y: h.Bounds.Y + 27})
	tt.Advance(100 * time.Millisecond)
	tt.Frame()
	if sn.expanded.Peek() {
		t.Fatal("the handle did not collapse it")
	}
	if !tt.HasText("Wide body") {
		t.Error("the body swapped at once: want the expanded body for the first 200 ms")
	}
	tt.Advance(time.Second)
	tt.Frame()
	if !tt.HasText("Slim") || navWidth(t, tt) != 64 {
		t.Errorf("after the animation: texts %q, width %v", tt.Texts(), navWidth(t, tt))
	}
	if sn.width.Peek() != 280 {
		t.Errorf("width %v after collapsing, want 280 kept to expand to", sn.width.Peek())
	}

	tt.MoveTo(ui.Point{X: 30, Y: 200})
	tt.Advance(time.Second)
	h, ok = tt.AccessByRole(ui.RoleButton, "Expand side nav")
	if !ok {
		t.Fatal("no Expand side nav handle")
	}
	tt.ClickAt(ui.Point{X: h.Bounds.X + 8, Y: h.Bounds.Y + 27})
	tt.Frame()
	if !sn.expanded.Peek() || !tt.HasText("Wide body") {
		t.Error("expanding: want the expanded body at once")
	}
	tt.Advance(time.Second)
	tt.Frame()
	if w := navWidth(t, tt); w != 280 {
		t.Errorf("expanded again to %v, want 280", w)
	}
}

func TestDraggableSideNavHandleShowsOnHover(t *testing.T) {
	tk := theme.Light()
	sn := newSideNav(0, true)
	tt := dsnTester(t, sn)
	tt.MoveTo(ui.Point{X: 600, Y: 200})
	tt.Advance(time.Second)
	tt.Frame()
	if got := testkit.PixelAt(tt, 800, 294.5, 200); !testkit.Near(got, tk.BgLayout) {
		t.Errorf("away from the nav, handle edge %+v: want hidden", got)
	}
	tt.MoveTo(ui.Point{X: 100, Y: 200})
	tt.Advance(time.Second)
	tt.Frame()
	if got := testkit.PixelAt(tt, 800, 294.5, 200); testkit.Near(got, tk.BgLayout) {
		t.Error("hovering the nav: want the handle shown")
	}

	sn = newSideNav(0, false)
	sn.p.ShowHandleWhenCollapsed = true
	tt = dsnTester(t, sn)
	tt.MoveTo(ui.Point{X: 600, Y: 200})
	tt.Advance(time.Second)
	tt.Frame()
	if got := testkit.PixelAt(tt, 800, 78.5, 200); testkit.Near(got, tk.BgLayout) {
		t.Error("collapsed with ShowHandleWhenCollapsed: want the handle shown")
	}

	sn = newSideNav(0, true)
	sn.p.NoHandle = true
	tt = dsnTester(t, sn)
	if _, ok := tt.AccessByRole(ui.RoleButton, "Collapse side nav"); ok {
		t.Error("NoHandle still has a handle")
	}
	sn = newSideNav(0, true)
	sn.p.NoExpand = true
	tt = dsnTester(t, sn)
	if _, ok := tt.AccessByRole(ui.RoleButton, "Collapse side nav"); ok {
		t.Error("NoExpand still has a handle")
	}
}

func TestDraggableSideNavResizes(t *testing.T) {
	sn := newSideNav(0, true)
	tt := dsnTester(t, sn)
	drag(tt, 280, 340, 100)
	if !sn.expanded.Peek() || sn.width.Peek() < 339 || sn.width.Peek() > 341 {
		t.Errorf("dragged to 340: width %v, expanded %v", sn.width.Peek(), sn.expanded.Peek())
	}
	if w := navWidth(t, tt); w < 339 || w > 341 {
		t.Errorf("shown %v wide, want 340", w)
	}

	sn = newSideNav(0, true)
	sn.p.MaxWidth = 360
	tt = dsnTester(t, sn)
	drag(tt, 280, 500, 100)
	if sn.width.Peek() != 360 {
		t.Errorf("past the max: width %v, want 360", sn.width.Peek())
	}

	sn = newSideNav(0, true)
	sn.p.Right = true
	tt = dsnTester(t, sn)
	drag(tt, 520, 480, 100)
	if sn.width.Peek() < 319 || sn.width.Peek() > 321 {
		t.Errorf("right side nav dragged 40 left: width %v, want 320", sn.width.Peek())
	}
}

func TestDraggableSideNavDragCollapsesAndExpands(t *testing.T) {
	sn := newSideNav(280, true)
	tt := dsnTester(t, sn)
	drag(tt, 280, 130, 100)
	if sn.expanded.Peek() {
		t.Fatal("dragged to 130 under the 136 threshold: still expanded")
	}
	if sn.width.Peek() != 280 || navWidth(t, tt) != 64 {
		t.Errorf("collapsed: width %v, shown %v, want 280 kept and 64 shown", sn.width.Peek(), navWidth(t, tt))
	}

	sn = newSideNav(280, true)
	tt = dsnTester(t, sn)
	drag(tt, 280, 140, 100)
	if !sn.expanded.Peek() || sn.width.Peek() < 139 || sn.width.Peek() > 141 {
		t.Errorf("dragged to 140 over the threshold: width %v, expanded %v", sn.width.Peek(), sn.expanded.Peek())
	}

	sn = newSideNav(280, false)
	tt = dsnTester(t, sn)
	drag(tt, 64, 220, 100)
	if !sn.expanded.Peek() || sn.width.Peek() < 219 || sn.width.Peek() > 221 {
		t.Errorf("collapsed dragged to 220: width %v, expanded %v", sn.width.Peek(), sn.expanded.Peek())
	}

	sn = newSideNav(280, true)
	sn.p.NoExpand = true
	tt = dsnTester(t, sn)
	drag(tt, 280, 100, 100)
	if !sn.expanded.Peek() || sn.width.Peek() < 99 || sn.width.Peek() > 101 {
		t.Errorf("NoExpand dragged to 100: width %v, expanded %v", sn.width.Peek(), sn.expanded.Peek())
	}
	drag(tt, 100, 20, 100)
	if sn.width.Peek() != 64 {
		t.Errorf("NoExpand past the minimum: width %v, want 64", sn.width.Peek())
	}
}

func TestDraggableSideNavNoResize(t *testing.T) {
	sn := newSideNav(280, true)
	sn.p.NoResize = true
	tt := dsnTester(t, sn)
	if _, ok := tt.AccessByRole(ui.RoleSeparator, "Resize side nav"); ok {
		t.Error("NoResize still has a resize seam")
	}
	drag(tt, 280, 340, 100)
	if sn.width.Peek() != 280 {
		t.Errorf("NoResize dragged: width %v", sn.width.Peek())
	}
}

func TestDraggableSideNavHandleHidesAfterAClickOnceThePointerLeaves(t *testing.T) {
	tk := theme.Light()
	sn := newSideNav(0, true)
	tt := dsnTester(t, sn)
	tt.MoveTo(ui.Point{X: 100, Y: 200})
	tt.Advance(time.Second)
	h, _ := tt.AccessByRole(ui.RoleButton, "Collapse side nav")
	tt.ClickAt(ui.Point{X: h.Bounds.X + 8, Y: h.Bounds.Y + 27})
	tt.Advance(time.Second)
	tt.MoveTo(ui.Point{X: 600, Y: 200})
	tt.Advance(time.Second)
	tt.Frame()
	if got := testkit.PixelAt(tt, 800, 78.5, 200); !testkit.Near(got, tk.BgLayout) {
		t.Errorf("handle edge %+v after the click and the pointer left: want hidden", got)
	}
}

func stableTester(t *testing.T, st *sideNavState) *ui.Tester {
	return testkit.NewTester(t, func() {
		theme.Apply()
		probe := ui.NewSignal(float32(0))
		ui.Row().Style(s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Stretch)).Children(func() {
			DraggableSideNav(st.width, st.expanded, st.p, func(nav SideNavState) {
				ui.Show(nav.Expanded, func() {
					b := ui.Box().Style(s.Height(20), s.AlignSelf(s.Stretch)).Label("wide")
					size := b.Size()
					ui.Watch(func() float32 { return size.Get().Width }, func(v, _ float32) { probe.Set(v) })
				}, func() {
					ui.Box().Style(s.Height(20), s.AlignSelf(s.Stretch)).Label("slim")
				})
			}).Label("sidenav")
			ui.Box().Style(s.Grow(1)).Children(func() {
				ui.Textf("%.0f", probe).Label("bodywidth")
			})
		})
	}, 800, 400)
}

func bodyWidth(t *testing.T, tt *ui.Tester, label string) float32 {
	t.Helper()
	info, ok := tt.AccessNamed(label)
	if !ok {
		t.Fatalf("no %s body", label)
	}
	return info.Bounds.W
}

func TestDraggableSideNavKeepsItsContentWidthWhileAnimating(t *testing.T) {
	sn := newSideNav(0, true)
	tt := stableTester(t, sn)
	tt.Frame()
	if !tt.HasText("279") {
		t.Fatalf("expanded body texts %q, want 279 wide inside the border", tt.Texts())
	}
	sn.expanded.Set(false)
	tt.Frame()
	tt.Advance(100 * time.Millisecond)
	tt.Frame()
	if nav := navWidth(t, tt); nav >= 279 || nav <= 64 {
		t.Fatalf("nav %v wide 100 ms into collapsing, want on its way", nav)
	}
	if !tt.HasText("279") {
		t.Errorf("collapsing: texts %q, want the body 279 kept and clipped", tt.Texts())
	}
	tt.Advance(time.Second)
	tt.Frame()
	if w := bodyWidth(t, tt, "slim"); w != 63 {
		t.Errorf("collapsed body %v wide, want 63", w)
	}

	sn.expanded.Set(true)
	tt.Frame()
	tt.Advance(50 * time.Millisecond)
	tt.Frame()
	if !tt.HasText("279") {
		t.Errorf("expanding: texts %q, want the body 279 at once", tt.Texts())
	}
}

func TestDraggableSideNavContentFollowsADrag(t *testing.T) {
	sn := newSideNav(0, true)
	tt := stableTester(t, sn)
	tt.Press(ui.Point{X: 280, Y: 100}, 0)
	for i := 1; i <= 5; i++ {
		tt.MoveTo(ui.Point{X: 280 + float32(i)*10, Y: 100})
		tt.Advance(16 * time.Millisecond)
	}
	tt.Frame()
	if nav := navWidth(t, tt); !tt.HasText(fmt.Sprintf("%.0f", nav-1)) {
		t.Errorf("dragging: texts %q, want the body %v wide filling the %v nav", tt.Texts(), nav-1, nav)
	}
	tt.Release(ui.Point{X: 330, Y: 100})
}

func TestDraggableSideNavRightKeepsContentAtTheOuterEdge(t *testing.T) {
	sn := newSideNav(0, true)
	sn.p.Right = true
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Row().Style(s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Stretch)).Children(func() {
			ui.Box().Style(s.Grow(1))
			DraggableSideNav(sn.width, sn.expanded, sn.p, func(SideNavState) {
				ui.Box().Style(s.Height(20), s.AlignSelf(s.Stretch)).Label("body")
			})
		})
	}, 800, 400)
	sn.expanded.Set(false)
	tt.Frame()
	tt.Advance(100 * time.Millisecond)
	tt.Frame()
	b, _ := tt.AccessNamed("body")
	if end := b.Bounds.X + b.Bounds.W; end != 800 {
		t.Errorf("right nav collapsing: body ends at %v, want held at the window's edge", end)
	}
}

func TestDraggableSideNavClipsItsContentWhileAnimating(t *testing.T) {
	ink := s.RGB(220, 30, 30)
	for _, right := range []bool{false, true} {
		sn := newSideNav(0, true)
		sn.p.Right = right
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			ui.Row().Style(s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Stretch)).Children(func() {
				nav := func() {
					DraggableSideNav(sn.width, sn.expanded, sn.p, func(SideNavState) {
						ui.Box().Style(s.Height(40), s.AlignSelf(s.Stretch), s.Background(ink))
					}).Label("sidenav")
				}
				if right {
					ui.Box().Style(s.Grow(1))
					nav()
				} else {
					nav()
					ui.Box().Style(s.Grow(1))
				}
			})
		}, 800, 400)
		sn.expanded.Set(false)
		tt.Frame()
		tt.Advance(100 * time.Millisecond)
		tt.Frame()
		nav, _ := tt.AccessNamed("sidenav")
		x := nav.Bounds.X + nav.Bounds.W + 20
		if right {
			x = nav.Bounds.X - 20
		}
		if got := testkit.PixelAt(tt, 800, x, 20); testkit.Near(got, ink) {
			t.Errorf("right %v: content shows at x %v outside the %+v nav", right, x, nav.Bounds)
		}
		if got := testkit.PixelAt(tt, 800, nav.Bounds.X+nav.Bounds.W/2, 20); !testkit.Near(got, ink) {
			t.Errorf("right %v: content %+v missing inside the nav", right, got)
		}
	}
}

func collapseTester(t *testing.T, st *sideNavState, seen *SideNavState) *ui.Tester {
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Row().Style(s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Stretch)).Children(func() {
			DraggableSideNav(st.width, st.expanded, st.p, func(nav SideNavState) { *seen = nav }).Label("sidenav")
			ui.Box().Style(s.Grow(1))
		})
	}, 800, 400)
}

func TestDraggableSideNavReportsCollapseWithItsWidth(t *testing.T) {
	var seen SideNavState
	sn := newSideNav(0, true)
	tt := collapseTester(t, sn, &seen)
	if seen.Collapse() != 0 || seen.RailWidth != 63 {
		t.Errorf("expanded: Collapse %v and a %v DIP rail, want 0 and 63", seen.Collapse(), seen.RailWidth)
	}
	sn.expanded.Set(false)
	tt.Frame()
	tt.Advance(100 * time.Millisecond)
	tt.Frame()
	nav := navWidth(t, tt)
	if want := 1 - (nav-64)/(280-64); abs(seen.Collapse()-want) > 0.05 {
		t.Errorf("collapsing at width %v: Collapse %v, want %v", nav, seen.Collapse(), want)
	}
	tt.Advance(time.Second)
	if seen.Collapse() != 1 || seen.Expanded() {
		t.Errorf("collapsed: Collapse %v, expanded %v, want 1", seen.Collapse(), seen.Expanded())
	}
}

func TestDraggableSideNavCollapseFollowsADrag(t *testing.T) {
	var seen SideNavState
	sn := newSideNav(0, true)
	tt := collapseTester(t, sn, &seen)
	tt.Press(ui.Point{X: 280, Y: 100}, 0)
	for i := 1; i <= 10; i++ {
		tt.MoveTo(ui.Point{X: 280 - float32(i)*10.8, Y: 100})
		tt.Advance(16 * time.Millisecond)
	}
	tt.Frame()
	if abs(seen.Collapse()-0.5) > 0.05 {
		t.Errorf("dragged halfway to the rail: Collapse %v, want 0.5", seen.Collapse())
	}
	tt.Release(ui.Point{X: 172, Y: 100})
	tt.Advance(time.Second)
	if seen.Collapse() != 0 {
		t.Errorf("released over the threshold: Collapse %v, want back at 0", seen.Collapse())
	}
}

func TestDraggableSideNavRailRowsShrinkWithoutAJump(t *testing.T) {
	sn := newSideNav(0, true)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Row().Style(s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Stretch)).Children(func() {
			DraggableSideNav(sn.width, sn.expanded, sn.p, func(nav SideNavState) {
				display.List(display.ListProps{Active: func() string { return "home" }, Collapse: nav.Collapse, RailWidth: nav.RailWidth,
					Items: []display.ListItem{{Key: "home", Label: "Home", Icon: lucide.House()}}})
			}).Label("sidenav")
			ui.Box().Style(s.Grow(1))
		})
	}, 800, 400)
	sn.expanded.Set(false)
	tt.Frame()
	prevRow, prevNav := float32(0), float32(0)
	for i := range 30 {
		tt.Advance(16 * time.Millisecond)
		tt.Frame()
		row, _ := tt.AccessByRole(ui.RoleButton, "Home")
		nav := navWidth(t, tt)
		if row.Bounds.X+row.Bounds.W > nav {
			t.Errorf("frame %d: row ends at %v past the %v nav", i, row.Bounds.X+row.Bounds.W, nav)
		}
		if i > 0 && prevRow-row.Bounds.W > (prevNav-nav)*1.2+0.5 {
			t.Errorf("frame %d: row narrowed %v while the nav narrowed %v", i, prevRow-row.Bounds.W, prevNav-nav)
		}
		prevRow, prevNav = row.Bounds.W, nav
	}
	row, _ := tt.AccessByRole(ui.RoleButton, "Home")
	if row.Bounds.W != row.Bounds.H || abs(row.Bounds.X+row.Bounds.W/2-31.5) > 0.5 {
		t.Errorf("collapsed row %+v, want a square centered in the 63 DIP rail", row.Bounds)
	}
}

func TestDraggableSideNavShortPullSnapsBackAndIgnoresRightButton(t *testing.T) {
	sn := newSideNav(280, false)
	tt := stableTester(t, sn)
	tt.Advance(time.Second)
	// Pull collapsed rail from 64 to 100 (below 136 expansion threshold) and release.
	tt.Press(ui.Point{X: 64, Y: 100}, 0)
	tt.MoveTo(ui.Point{X: 100, Y: 100})
	tt.Release(ui.Point{X: 100, Y: 100})
	tt.Advance(time.Second)
	tt.Frame()
	if sn.expanded.Peek() {
		t.Fatal("short pull unexpectedly expanded nav")
	}
	if w := navWidth(t, tt); abs(w-64) > 1 {
		t.Fatalf("nav width after short pull = %v, want snapped back to 64", w)
	}
	// Secondary button drag must not resize.
	tt.PressButton(ui.Point{X: 64, Y: 100}, 1, 1)
	tt.MoveTo(ui.Point{X: 220, Y: 100})
	tt.ReleaseButton(ui.Point{X: 220, Y: 100}, 1)
	tt.Advance(time.Second)
	if sn.expanded.Peek() || abs(navWidth(t, tt)-64) > 1 {
		t.Fatalf("right-button drag changed nav: expanded=%v width=%v", sn.expanded.Peek(), navWidth(t, tt))
	}
}
