package layout

import (
	"fmt"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

var rowColor = s.RGB(60, 60, 60)

func scrollTester(t *testing.T, p ScrollAreaProps) *ui.Tester {
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Children(func() {
			ScrollArea(p, func() {
				ui.Column().Children(func() {
					for range 30 {
						ui.Box().Style(s.Height(30), s.AlignSelf(s.Stretch), s.Background(rowColor))
					}
				})
			}).Style(s.Width(300), s.Height(200))
		})
	}, 300, 300)
}

func faded(tt *ui.Tester, y float32) bool {
	return !testkit.Near(testkit.PixelAt(tt, 300, 150, y), rowColor)
}

func TestScrollAreaFadesOnlyTheEdgesItCanScrollToward(t *testing.T) {
	tt := scrollTester(t, ScrollAreaProps{Fade: true})
	tt.Frame()
	if faded(tt, 1) {
		t.Error("at the top: top edge faded with nothing above")
	}
	if !faded(tt, 199) {
		t.Error("at the top: bottom edge not faded with more below")
	}
	if faded(tt, 100) {
		t.Error("middle of the viewport faded")
	}
	tt.Scroll(ui.Point{X: 150, Y: 100}, 0, 300)
	tt.Advance(time.Second)
	if !faded(tt, 1) || !faded(tt, 199) {
		t.Errorf("scrolled to the middle: top faded %v, bottom faded %v, want both", faded(tt, 1), faded(tt, 199))
	}
	tt.Scroll(ui.Point{X: 150, Y: 100}, 0, 5000)
	tt.Advance(time.Second)
	if !faded(tt, 1) || faded(tt, 199) {
		t.Errorf("at the end: top faded %v, bottom faded %v, want only the top", faded(tt, 1), faded(tt, 199))
	}
}

func TestScrollAreaWithoutFadeShowsItsEdges(t *testing.T) {
	tt := scrollTester(t, ScrollAreaProps{})
	tt.Frame()
	if faded(tt, 199) {
		t.Error("bottom edge faded without Fade")
	}
}

func labeledScrollTester(t *testing.T, p ScrollAreaProps) *ui.Tester {
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Children(func() {
			ScrollArea(p, func() {
				ui.Column().Children(func() {
					for i := range 30 {
						ui.Box().Style(s.Height(30), s.AlignSelf(s.Stretch), s.Background(rowColor)).
							Label(fmt.Sprintf("row%d", i))
					}
				})
			}).Style(s.Width(300), s.Height(200))
		})
	}, 400, 300)
}

func TestScrollAreaScrollsItsContentAndTracksState(t *testing.T) {
	state := ui.NewScrollState()
	tt := labeledScrollTester(t, ScrollAreaProps{State: state})
	tt.Frame()
	top, _ := tt.AccessNamed("row0")
	tt.Scroll(ui.Point{X: 150, Y: 100}, 0, 120)
	tt.Advance(time.Second)
	if y := state.Y(); y <= 0 || y > 120.5 {
		t.Errorf("scrolled to %v, want 120", y)
	}
	if state.MaxY() != 700 {
		t.Errorf("MaxY %v, want 700", state.MaxY())
	}
	if moved, _ := tt.AccessNamed("row0"); moved.Bounds.Y >= top.Bounds.Y {
		t.Errorf("row0 at %v after scrolling, was %v", moved.Bounds.Y, top.Bounds.Y)
	}
	state.ScrollTo(0, 300)
	tt.Advance(time.Second)
	tt.Frame()
	if moved, _ := tt.AccessNamed("row0"); moved.Bounds.Y > top.Bounds.Y-290 {
		t.Errorf("row0 at %v after ScrollTo(0, 300), want it 300 up", moved.Bounds.Y)
	}
	if y := state.Y(); y < 299 || y > 301 {
		t.Errorf("state Y %v after ScrollTo(0, 300)", y)
	}
}

func TestScrollAreaScrollsHorizontally(t *testing.T) {
	state := ui.NewScrollState()
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Children(func() {
			ScrollArea(ScrollAreaProps{Direction: Horizontal, State: state}, func() {
				ui.Row().Style(s.Gap(10)).Children(func() {
					for i := range 20 {
						ui.Box().Style(s.Width(100), s.Height(40), s.Background(rowColor)).
							Label(fmt.Sprintf("cell%d", i))
					}
				})
			}).Style(s.Width(300), s.Height(100))
		})
	}, 400, 200)
	tt.Frame()
	first, _ := tt.AccessNamed("cell0")
	tt.Scroll(ui.Point{X: 150, Y: 50}, 200, 0)
	tt.Advance(time.Second)
	if x := state.X(); x <= 0 || x > 200.5 {
		t.Errorf("scrolled across to %v, want 200", x)
	}
	if moved, _ := tt.AccessNamed("cell0"); moved.Bounds.X >= first.Bounds.X {
		t.Errorf("cell0 at %v after scrolling, was %v", moved.Bounds.X, first.Bounds.X)
	}
}
