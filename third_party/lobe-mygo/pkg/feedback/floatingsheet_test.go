package feedback

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type sheetApp struct {
	open    *ui.Signal[bool]
	p       FloatingSheetProps
	snapped []float32
}

func newSheetApp(open bool) *sheetApp {
	return &sheetApp{open: ui.NewSignal(open)}
}

func sheetTester(t *testing.T, a *sheetApp) *ui.Tester {
	t.Helper()
	if a.p.Title == "" {
		a.p.Title = "Notes"
	}
	a.p.OnSnapPointChange = func(v float32) { a.snapped = append(a.snapped, v) }
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Width(600), s.Height(500)).Children(func() {
			page := ui.Box().Label("page")
			if a.p.Inline {
				page.Style(s.Grow(1))
			} else {
				page.Style(s.Width(s.Fill), s.Height(s.Fill))
			}
			FloatingSheet(a.open, a.p, func() { ui.Text("Sheet body") }).Label("sheet")
		})
	}, 700, 600)
}

func sheetBounds(t *testing.T, tt *ui.Tester) ui.Rect {
	t.Helper()
	info, ok := tt.AccessNamed("sheet")
	if !ok {
		t.Fatal("no sheet")
	}
	return info.Bounds
}

func sheetDrag(tt *ui.Tester, x, y0, y1 float32, steps int, step time.Duration) {
	tt.Press(ui.Point{X: x, Y: y0}, 0)
	for i := 1; i <= steps; i++ {
		tt.MoveTo(ui.Point{X: x, Y: y0 + (y1-y0)*float32(i)/float32(steps)})
		if step > 0 {
			tt.Advance(step)
		}
	}
	tt.Release(ui.Point{X: x, Y: y1})
	settle(tt)
}

func TestFloatingSheetRestsAtTheBottom(t *testing.T) {
	a := newSheetApp(true)
	tt := sheetTester(t, a)
	settle(tt)
	r := sheetBounds(t, tt)
	if r.X != 0 || r.W != 600 || r.H != 200 || r.Y+r.H != 500 {
		t.Errorf("sheet %+v, want 600 × 200 along the container's bottom", r)
	}
	if !tt.HasText("Notes") || !tt.HasText("Sheet body") {
		t.Errorf("texts %q, want the title and the body", tt.Texts())
	}
	tk := theme.Light()
	if got := testkit.PixelAt(tt, 700, r.X+1, r.Y+1); testkit.Near(got, tk.BgContainer) {
		t.Error("square top corner: want rounded")
	}
	if got := testkit.PixelAt(tt, 700, r.X+1, r.Y+r.H-1); !testkit.Near(got, tk.BgContainer) {
		t.Errorf("bottom corner %+v, want square", got)
	}
	if got := testkit.PixelAt(tt, 700, 300, r.Y+10); !testkit.Near(got, tk.BorderSecondary) {
		t.Errorf("handle %+v, want a bar at the top middle", got)
	}
}

func TestFloatingSheetHeights(t *testing.T) {
	for _, cs := range []struct {
		p    FloatingSheetProps
		want float32
	}{
		{FloatingSheetProps{RestingHeight: 0.5}, 250},
		{FloatingSheetProps{RestingHeight: 0.95}, 400},
		{FloatingSheetProps{RestingHeight: 100}, 200},
		{FloatingSheetProps{MinHeight: 120}, 120},
		{FloatingSheetProps{RestingHeight: 0.95, MaxHeight: 300}, 300},
	} {
		a := newSheetApp(true)
		a.p = cs.p
		tt := sheetTester(t, a)
		settle(tt)
		if r := sheetBounds(t, tt); r.H != cs.want {
			t.Errorf("%+v: height %v, want %v", cs.p, r.H, cs.want)
		}
	}
}

func TestFloatingSheetOpensAndClosesByHeight(t *testing.T) {
	a := newSheetApp(false)
	tt := sheetTester(t, a)
	settle(tt)
	if tt.HasText("Sheet body") {
		t.Error("closed sheet shows its body")
	}
	a.open.Set(true)
	tt.Frame()
	tt.Advance(60 * time.Millisecond)
	tt.Frame()
	if r := sheetBounds(t, tt); r.H <= 0 || r.H >= 200 {
		t.Errorf("opening: height %v, want growing toward 200", r.H)
	}
	settle(tt)
	a.open.Set(false)
	settle(tt)
	if tt.HasText("Sheet body") {
		t.Error("closed sheet still shows its body")
	}
}

func TestFloatingSheetDragResizesAndDismisses(t *testing.T) {
	a := newSheetApp(true)
	tt := sheetTester(t, a)
	settle(tt)
	sheetDrag(tt, 300, 312, 212, 10, 30*time.Millisecond)
	if r := sheetBounds(t, tt); r.H != 300 {
		t.Errorf("dragged up 100: height %v, want 300", r.H)
	}
	sheetDrag(tt, 300, 212, 0, 10, 30*time.Millisecond)
	if r := sheetBounds(t, tt); r.H != 400 {
		t.Errorf("dragged past the max: height %v, want 400", r.H)
	}
	sheetDrag(tt, 300, 112, 330, 10, 30*time.Millisecond)
	if r := sheetBounds(t, tt); r.H != 200 || !a.open.Peek() {
		t.Errorf("dragged under the min: height %v, open %v, want back at 200", r.H, a.open.Peek())
	}
	sheetDrag(tt, 300, 312, 480, 10, 30*time.Millisecond)
	if a.open.Peek() {
		t.Error("dragged under a quarter of the min: still open")
	}

	a = newSheetApp(true)
	a.p = FloatingSheetProps{NoDismiss: true}
	tt = sheetTester(t, a)
	settle(tt)
	sheetDrag(tt, 300, 312, 480, 10, 30*time.Millisecond)
	if r := sheetBounds(t, tt); !a.open.Peek() || r.H != 200 {
		t.Errorf("NoDismiss dragged down: open %v, height %v", a.open.Peek(), r.H)
	}
}

func TestFloatingSheetSnapPoints(t *testing.T) {
	a := newSheetApp(true)
	a.p = FloatingSheetProps{SnapPoints: []float32{0.4, 0.6, 0.9}}
	tt := sheetTester(t, a)
	settle(tt)
	if r := sheetBounds(t, tt); r.H != 200 {
		t.Fatalf("resting %v, want the lowest snap point 200", r.H)
	}
	sheetDrag(tt, 300, 312, 222, 10, 30*time.Millisecond)
	if r := sheetBounds(t, tt); r.H != 300 {
		t.Errorf("dragged up 90 slowly: height %v, want the closest snap point 300", r.H)
	}
	if len(a.snapped) != 1 || a.snapped[0] != 0.6 {
		t.Errorf("OnSnapPointChange got %v, want [0.6]", a.snapped)
	}
	sheetDrag(tt, 300, 212, 182, 2, 0)
	if r := sheetBounds(t, tt); r.H != 400 {
		t.Errorf("flung up 30: height %v, want the next snap point 400", r.H)
	}
	sheetDrag(tt, 300, 112, 142, 2, 0)
	sheetDrag(tt, 300, 212, 242, 2, 0)
	if r := sheetBounds(t, tt); r.H != 200 {
		t.Errorf("flung down twice: height %v, want 200", r.H)
	}
	sheetDrag(tt, 300, 312, 342, 2, 0)
	if a.open.Peek() {
		t.Error("flung down from the lowest snap point: still open")
	}
}

func TestFloatingSheetActiveSnapPoint(t *testing.T) {
	a := newSheetApp(true)
	a.p = FloatingSheetProps{SnapPoints: []float32{0.4, 0.6}, ActiveSnapPoint: 0.6}
	tt := sheetTester(t, a)
	settle(tt)
	if r := sheetBounds(t, tt); r.H != 300 {
		t.Errorf("ActiveSnapPoint 0.6: height %v, want 300", r.H)
	}
	a = newSheetApp(true)
	a.p = FloatingSheetProps{SnapPoints: []float32{0.4, 0.6}, ActiveSnapPoint: 0.4}
	tt = sheetTester(t, a)
	settle(tt)
	if r := sheetBounds(t, tt); r.H != 200 {
		t.Errorf("ActiveSnapPoint 0.4: height %v, want 200", r.H)
	}
}

func TestFloatingSheetHeaderActionsDoNotDrag(t *testing.T) {
	clicks := 0
	a := newSheetApp(true)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Width(600), s.Height(500)).Children(func() {
			ui.Box().Style(s.Width(s.Fill), s.Height(s.Fill))
			FloatingSheet(a.open, FloatingSheetProps{Title: "Notes", HeaderActions: func() {
				ui.Box().Label("Tag").Style(s.Width(24), s.Height(24))
				ui.ButtonBase().Label("Pin").Style(s.Width(24), s.Height(24)).OnClick(func() { clicks++ })
			}}, func() {}).Label("sheet")
		})
	}, 700, 600)
	settle(tt)
	pin, _ := tt.AccessByRole(ui.RoleButton, "Pin")
	x, y := pin.Bounds.X+12, pin.Bounds.Y+12
	if pin.Bounds.X+pin.Bounds.W != 584 {
		t.Errorf("Pin ends at %v, want 16 in from the right", pin.Bounds.X+pin.Bounds.W)
	}
	sheetDrag(tt, x, y, y-100, 10, 30*time.Millisecond)
	if r := sheetBounds(t, tt); r.H != 200 {
		t.Errorf("dragging from an action resized the sheet to %v", r.H)
	}
	tag, _ := tt.AccessNamed("Tag")
	sheetDrag(tt, tag.Bounds.X+12, tag.Bounds.Y+12, tag.Bounds.Y-88, 10, 30*time.Millisecond)
	if r := sheetBounds(t, tt); r.H != 200 {
		t.Errorf("dragging from a plain action resized the sheet to %v", r.H)
	}
}

func TestFloatingSheetInlineOverlapsUpward(t *testing.T) {
	a := newSheetApp(true)
	a.p = FloatingSheetProps{Inline: true}
	tt := sheetTester(t, a)
	settle(tt)
	page, _ := tt.AccessNamed("page")
	if page.Bounds.H != 300 {
		t.Errorf("inline: page %v tall, want the room the sheet leaves", page.Bounds.H)
	}
	sheetDrag(tt, 300, 312, 212, 10, 30*time.Millisecond)
	r := sheetBounds(t, tt)
	page, _ = tt.AccessNamed("page")
	if r.H != 300 || r.Y+r.H != 500 || page.Bounds.H != 300 {
		t.Errorf("inline dragged up: sheet %+v, page %v tall, want the sheet over the page", r, page.Bounds.H)
	}
}

func TestFloatingSheetVariants(t *testing.T) {
	tk := theme.Light()
	a := newSheetApp(true)
	a.p = FloatingSheetProps{Embedded: true}
	tt := sheetTester(t, a)
	settle(tt)
	r := sheetBounds(t, tt)
	if got := testkit.PixelAt(tt, 700, 300, r.Y+0.5); !testkit.Near(got, testkit.Over(tk.BgContainer, tk.BorderSecondary)) {
		t.Errorf("embedded top edge %+v, want the border", got)
	}
	if got := testkit.PixelAt(tt, 700, 300, r.Y-0.5); !testkit.Near(got, tk.BgLayout) {
		t.Errorf("above the embedded sheet %+v, want no shadow", got)
	}
	a = newSheetApp(true)
	tt = sheetTester(t, a)
	settle(tt)
	if got := testkit.PixelAt(tt, 700, 300, r.Y-0.5); testkit.Near(got, tk.BgLayout) {
		t.Error("above the elevated sheet: want its shadow")
	}
}

func TestFloatingSheetRestsAtTheLowestSnapPoint(t *testing.T) {
	a := newSheetApp(true)
	a.p = FloatingSheetProps{SnapPoints: []float32{0.7, 0.5}}
	tt := sheetTester(t, a)
	settle(tt)
	if r := sheetBounds(t, tt); r.H != 250 {
		t.Errorf("resting %v, want the lowest snap point 250", r.H)
	}
}

func TestFloatingSheetDragStopsAtTheMax(t *testing.T) {
	a := newSheetApp(true)
	tt := sheetTester(t, a)
	settle(tt)
	tt.Press(ui.Point{X: 300, Y: 312}, 0)
	for i := 1; i <= 10; i++ {
		tt.MoveTo(ui.Point{X: 300, Y: 312 - 30*float32(i)})
		tt.Advance(16 * time.Millisecond)
	}
	tt.Frame()
	if r := sheetBounds(t, tt); r.H != 400 {
		t.Errorf("held 300 up: height %v, want stopped at 400", r.H)
	}
	tt.Release(ui.Point{X: 300, Y: 12})
}

func TestFloatingSheetShowsWhenOpenFromTheStart(t *testing.T) {
	a := newSheetApp(true)
	tt := sheetTester(t, a)
	if r := sheetBounds(t, tt); r.H != 200 {
		t.Errorf("height %v without any input, want 200", r.H)
	}
}

func TestFloatingSheetSettlesAfterReleaseWithoutMoreInput(t *testing.T) {
	a := newSheetApp(true)
	tt := sheetTester(t, a)
	tt.Press(ui.Point{X: 300, Y: 312}, 0)
	for _, y := range []float32{332, 352, 372, 392} {
		tt.MoveTo(ui.Point{X: 300, Y: y})
		tt.Advance(50 * time.Millisecond)
	}
	tt.Release(ui.Point{X: 300, Y: 392})
	tt.Advance(time.Second)
	if r := sheetBounds(t, tt); r.H != 200 {
		t.Errorf("released under the min: height %v a second later, want back at 200", r.H)
	}
}
