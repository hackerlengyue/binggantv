package theme

import (
	"testing"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func elevatedPixels(t *testing.T, dark bool, level Elevation) (bg, aboveTop, belowBottom s.Color) {
	t.Helper()
	tt := ui.NewTesterWith(func() {
		Apply()
		tk := Of()
		ui.Column().Style(
			s.Width(s.Fill),
			s.Height(s.Fill),
			s.Justify(s.Center),
			s.Align(s.Center),
			s.Background(tk.BgLayout),
		).Children(func() {
			tk.Elevate(ui.Box().Style(s.Width(100), s.Height(60), s.Background(tk.BgElevated)), level)
		})
	}, 200, 200, ui.TesterOptions{Dark: dark})
	img := tt.Image()
	scale := img.Bounds().Dx() / 200
	at := func(x, y float32) s.Color {
		p := img.RGBAAt(int(x*float32(scale)), int(y*float32(scale)))
		return s.RGB(p.R, p.G, p.B)
	}
	return at(5, 5), at(100, 69.5), at(100, 150)
}

func luma(c s.Color) int { return int(c.R) + int(c.G) + int(c.B) }

func TestElevateDrawsTheRingAroundTheBox(t *testing.T) {
	for _, level := range []Elevation{BoxShadow, BoxShadowSecondary, BoxShadowTertiary} {
		bg, edge, _ := elevatedPixels(t, false, level)
		if luma(edge) >= luma(bg) {
			t.Errorf("light level %v: edge %+v not darker than background %+v", level, edge, bg)
		}
		bg, edge, _ = elevatedPixels(t, true, level)
		if luma(edge) <= luma(bg) {
			t.Errorf("dark level %v: edge %+v not lighter than background %+v", level, edge, bg)
		}
	}
}

func TestBoxShadowReachesFurtherThanTertiary(t *testing.T) {
	bg, _, deep := elevatedPixels(t, false, BoxShadow)
	_, _, shallow := elevatedPixels(t, false, BoxShadowTertiary)
	if luma(deep) >= luma(bg) {
		t.Errorf("BoxShadow 20 DIPs below = %+v, want darker than %+v", deep, bg)
	}
	if shallow != bg {
		t.Errorf("BoxShadowTertiary 20 DIPs below = %+v, want background %+v", shallow, bg)
	}
}

func TestElevateUpdatesWhenWindowSwitchesToDark(t *testing.T) {
	gray := s.RGB(128, 128, 128)
	tt := ui.NewTester(func() {
		Apply()
		tk := Of()
		ui.Column().Style(
			s.Width(s.Fill),
			s.Height(s.Fill),
			s.Justify(s.Center),
			s.Align(s.Center),
			s.Background(gray),
		).Children(func() {
			tk.Elevate(ui.Box().Style(s.Width(100), s.Height(60), s.Background(gray)), BoxShadowTertiary)
		})
	}, 200, 200)
	at := func(tt *ui.Tester, x, y float32) s.Color {
		img := tt.Image()
		scale := img.Bounds().Dx() / 200
		p := img.RGBAAt(int(x*float32(scale)), int(y*float32(scale)))
		return s.RGB(p.R, p.G, p.B)
	}
	lightEdge := at(tt, 100, 69.5)
	tt.SetDark(true)
	darkEdge := at(tt, 100, 69.5)
	if luma(darkEdge) <= luma(lightEdge) {
		t.Fatalf("elevate ring did not switch to dark: light=%+v dark=%+v", lightEdge, darkEdge)
	}
}
