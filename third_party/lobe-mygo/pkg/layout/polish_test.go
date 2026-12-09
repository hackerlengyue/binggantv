package layout

import (
	"slices"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func TestBlockClickableDisabledCursor(t *testing.T) {
	disabled := ui.NewSignal(true)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Block(BlockProps{Clickable: true}).
			Label("Card").
			Disabled(disabled).
			Style(s.Width(100), s.Height(40))
	}), 300, 120)
	info, ok := tt.AccessByRole(ui.RoleButton, "Card")
	if !ok {
		t.Fatal("no Card block")
	}
	mid := ui.Point{X: info.Bounds.X + info.Bounds.W/2, Y: info.Bounds.Y + info.Bounds.H/2}
	tt.MoveTo(mid)
	if got := tt.Cursor(); got != s.CursorNotAllowed {
		t.Errorf("disabled clickable Block cursor = %v, want CursorNotAllowed", got)
	}
	disabled.Set(false)
	tt.Frame()
	tt.MoveTo(ui.Point{X: 0, Y: 0})
	tt.MoveTo(mid)
	if got := tt.Cursor(); got != s.CursorPointer {
		t.Errorf("enabled clickable Block cursor = %v, want CursorPointer", got)
	}
}

func TestScrollAreaShortViewportFadeStopsMonotonic(t *testing.T) {
	g := fadeGradient(180, 50, 40, 40)
	if len(g.Stops) != 4 {
		t.Fatalf("got %d stops, want 4", len(g.Stops))
	}
	for i := 1; i < len(g.Stops); i++ {
		if g.Stops[i].At < g.Stops[i-1].At {
			t.Errorf("non-monotonic stops at %d: %+v", i, g.Stops)
		}
	}
	if g.Stops[1].At != 0.5 || g.Stops[2].At != 0.5 {
		t.Errorf("short viewport stops = [%v, %v], want [0.5, 0.5]", g.Stops[1].At, g.Stops[2].At)
	}

	state := ui.NewScrollState()
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Box().Style(s.Width(120), s.Height(50)).Children(func() {
			ScrollArea(ScrollAreaProps{Fade: true, State: state}, func() {
				ui.Box().Style(s.Width(120), s.Height(200))
			})
		})
	}, 160, 80)
	state.ScrollTo(0, 25)
	tt.Frame()
}

func TestDividerRoleOrientationAndScopedDashedRepaint(t *testing.T) {
	t.Run("horizontal and vertical separator roles", func(t *testing.T) {
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			ui.Column().Style(s.Width(200), s.Padding(8)).Children(func() {
				Divider(DividerProps{})
			})
		}, 220, 60)
		sep, ok := tt.AccessByRole(ui.RoleSeparator, "")
		if !ok {
			t.Fatal("horizontal Divider missing RoleSeparator")
		}
		if sep.Vertical {
			t.Error("horizontal Divider reported Vertical=true")
		}

		ttV := testkit.NewTester(t, func() {
			theme.Apply()
			ui.Row().Style(s.Height(40), s.Padding(8)).Children(func() {
				Divider(DividerProps{Vertical: true})
			})
		}, 100, 60)
		sepV, ok := ttV.AccessByRole(ui.RoleSeparator, "")
		if !ok {
			t.Fatal("vertical Divider missing RoleSeparator")
		}
		if !sepV.Vertical {
			t.Error("vertical Divider did not report Vertical=true")
		}
	})

	t.Run("dashed divider follows token-only Scope and inactive window", func(t *testing.T) {
		winCfg := theme.NewConfig(*theme.Light(), *theme.Dark())
		customColor := s.RGB(0xD9, 0x26, 0x72)
		derived := theme.DeriveTheme(winCfg.Theme(false), func(th *ui.Theme, tk *theme.Tokens) {
			tk.BorderSecondary = customColor
		})
		useCustom := ui.NewSignal(false)
		tt := testkit.NewTester(t, func() {
			winCfg.Apply()
			theme.Scope(func() *ui.Theme {
				if useCustom.Get() {
					return derived
				}
				return winCfg.Theme(false)
			}).Children(func() {
				ui.Column().Style(s.Width(120), s.Padding(20)).Children(func() {
					Divider(DividerProps{Dashed: true})
				})
			})
		}, 160, 60)
		tt.Frame()

		sep, ok := tt.AccessByRole(ui.RoleSeparator, "")
		if !ok {
			t.Fatal("no dashed Divider")
		}
		sample := func() s.Color {
			return testkit.PixelAt(tt, 160, sep.Bounds.X+2, sep.Bounds.Y+sep.Bounds.H/2)
		}
		baseColor := theme.Light().BorderSecondary
		if !testkit.Near(sample(), baseColor) {
			t.Fatalf("initial dashed divider = %+v, want %+v", sample(), baseColor)
		}
		useCustom.Set(true)
		tt.Frame()
		if !testkit.Near(sample(), customColor) {
			t.Errorf("scoped dashed divider = %+v, want %+v", sample(), customColor)
		}
		tt.SetWindowActive(false)
		tt.Frame()
		if !testkit.Near(sample(), customColor) {
			t.Errorf("inactive window scoped dashed divider = %+v, want %+v", sample(), customColor)
		}
		tt.SetWindowActive(true)
		useCustom.Set(false)
		tt.Frame()
		if !testkit.Near(sample(), baseColor) {
			t.Errorf("restored dashed divider = %+v, want %+v", sample(), baseColor)
		}
	})
}

func TestDraggableSideNavHandleExpandedAndDoesNotStealAdjacentClicks(t *testing.T) {
	w := ui.NewSignal(float32(220))
	expanded := ui.NewSignal(false)
	contentClicks := 0

	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Row().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			DraggableSideNav(w, expanded, DraggableSideNavProps{NoResize: true}, func(nav SideNavState) {})
			ui.Box().Style(s.Grow(1), s.Height(s.Fill), s.Align(s.Start), s.Justify(s.Center)).Children(func() {
				ui.ButtonBase().Label("Adjacent").Style(s.Width(40), s.Height(80)).OnClick(func() {
					contentClicks++
				})
			})
		})
	}, 400, 200)
	tt.Advance(time.Second)
	tt.Frame()

	handle, ok := tt.AccessByRole(ui.RoleButton, "Expand side nav")
	if !ok {
		t.Fatal("no Expand side nav handle")
	}
	if handle.Expanded {
		t.Error("collapsed handle Expanded = true, want false")
	}
	// Click 8 DIPs past the collapsed seam (X = 64 + 8 = 72, Y = 100), right over the invisible handle.
	tt.ClickAt(ui.Point{X: 72, Y: 100})
	tt.Frame()
	if contentClicks != 1 {
		t.Errorf("contentClicks = %d, want 1 (invisible handle stole the click)", contentClicks)
	}
	if expanded.Peek() {
		t.Error("invisible handle expanded the sidebar when clicking adjacent content")
	}

	// Keyboard Tab still reaches and reveals the handle.
	for range 4 {
		if tt.Focused("Expand side nav") {
			break
		}
		tt.Key(0, ui.KeyTab)
	}
	if !tt.Focused("Expand side nav") {
		t.Fatal("Tab could not focus hidden sideNavHandle")
	}
	tt.Key(0, ui.KeySpace)
	tt.Advance(time.Second)
	tt.Frame()
	if !expanded.Peek() {
		t.Error("Space on focused handle did not expand sidebar")
	}
	handle, ok = tt.AccessByRole(ui.RoleButton, "Collapse side nav")
	if !ok || !handle.Expanded {
		t.Errorf("expanded handle ok=%v Expanded=%v, want ok=true Expanded=true", ok, handle.Expanded)
	}
}

func TestDraggablePanelHandleExpandedAndDoesNotStealAdjacentClicks(t *testing.T) {
	size := ui.NewSignal(float32(200))
	expanded := ui.NewSignal(true)
	contentClicks := 0

	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Row().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			ui.Box().Style(s.Grow(1), s.Height(s.Fill), s.Align(s.End), s.Justify(s.Center)).Children(func() {
				ui.ButtonBase().Label("Adjacent").Style(s.Width(40), s.Height(80)).OnClick(func() {
					contentClicks++
				})
			})
			DraggablePanel(size, expanded, DraggablePanelProps{Placement: Right}, func() {})
		})
	}, 400, 200)
	tt.MoveTo(ui.Point{X: 10, Y: 10})
	tt.Advance(time.Second)
	tt.Frame()

	toggle, ok := tt.AccessByRole(ui.RoleButton, "Collapse panel")
	if !ok {
		t.Fatal("no Collapse panel toggle")
	}
	if !toggle.Expanded {
		t.Error("expanded panel toggle Expanded = false, want true")
	}
	// Panel is at X=200..400; protruding toggle is at X=192..208. Click X=195, Y=100 on Adjacent button.
	tt.ClickAt(ui.Point{X: 195, Y: 100})
	tt.Frame()
	if contentClicks != 1 {
		t.Errorf("contentClicks = %d, want 1 (invisible panel toggle stole the click)", contentClicks)
	}
	if !expanded.Peek() {
		t.Error("invisible panel toggle collapsed the panel when clicking adjacent content")
	}
}

func TestSortableListDropOverlayKeepsMovedRowHeight(t *testing.T) {
	type item struct {
		id string
		h  float32
	}
	items := ui.NewSignalFunc([]item{
		{id: "short", h: 60},
		{id: "tall", h: 120},
	}, slices.Equal)
	var overlayEl ui.Element
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Box().Style(s.Width(260), s.Padding(16)).Children(func() {
			SortableList(items, func(it item) string { return it.id }, SortableListProps{
				Overlay: func(index int) {
					overlayEl = ui.Box().Style(s.Width(s.Fill), s.Height(s.Fill)).Label("DragOverlay")
				},
			}, func(it item, handle func()) {
				ui.Row().Style(s.Height(it.h), s.Align(s.Center), s.Gap(8)).Children(func() {
					handle()
					ui.Text(it.id)
				})
			})
		})
	}, 320, 300)
	tt.Frame()

	// Find the first row's reorder handle and drag it past the tall row.
	var hs []ui.AccessInfo
	for _, n := range tt.AccessAll() {
		if n.Role == ui.RoleButton && n.Name == "Reorder" {
			hs = append(hs, n)
		}
	}
	if len(hs) != 2 {
		t.Fatalf("got %d handles, want 2", len(hs))
	}
	h0 := hs[0].Bounds
	start := ui.Point{X: h0.X + h0.W/2, Y: h0.Y + h0.H/2}
	end := ui.Point{X: start.X, Y: start.Y + 130}
	tt.Press(start, 0)
	tt.MoveTo(end)
	tt.Frame()
	tt.Release(end)
	tt.Advance(50 * time.Millisecond)
	tt.Frame()

	if !overlayEl.Valid() {
		t.Fatal("settling overlay not present during drop glide")
	}
	gotH := overlayEl.LayoutBounds().H
	if gotH != 60 {
		t.Errorf("settling overlay height = %v, want 60 (moved row height, not swapped row's 120)", gotH)
	}
	_ = overlayEl
}
