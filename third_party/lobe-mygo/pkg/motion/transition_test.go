package motion

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// motionTester shows a box carrying the preset in a column whose first
// layout is already on screen, returning the Tester and what shows it.
func motionTester(t *testing.T, p Preset) (*ui.Tester, *ui.Signal[bool]) {
	t.Helper()
	shown := ui.NewSignal(false)
	tt := ui.NewTester(func() {
		ui.Column().Style(
			s.Width(s.Fill),
			s.Height(s.Fill),
			s.Justify(s.Center),
			s.Align(s.Center),
		).Children(func() {
			ui.Show(shown, func() {
				ui.Box().Style(
					s.Width(120),
					s.Height(80),
					s.Background(s.RGB(30, 30, 30)),
					p.Attr(),
				)
			})
		})
	}, 300, 300)
	return tt, shown
}

// The tester's frames land on display refreshes, so a transition plays
// within a couple of refreshes of its duration.
func checkPlays(t *testing.T, tt *ui.Tester, what string, want time.Duration) {
	t.Helper()
	tt.Advance(want - 48*time.Millisecond)
	if !tt.Animating() {
		t.Errorf("%s played in under %v, want %v", what, want, want)
	}
	tt.Advance(64 * time.Millisecond)
	if tt.Animating() {
		t.Errorf("%s still playing after %v", what, want)
	}
}

func TestPresetEnterAndExitDurations(t *testing.T) {
	cases := []struct {
		name        string
		p           Preset
		enter, exit time.Duration
	}{
		{"popup", Popup(), 150 * time.Millisecond, 75 * time.Millisecond},
		{"modal", Modal(), 220 * time.Millisecond, 120 * time.Millisecond},
		{"backdrop", Backdrop(), 180 * time.Millisecond, 180 * time.Millisecond},
		{"drawer", Drawer(Right), 300 * time.Millisecond, 220 * time.Millisecond},
		{"collapse", Collapse(), 200 * time.Millisecond, 200 * time.Millisecond},
		{"toast", Toast(Bottom), 400 * time.Millisecond, 400 * time.Millisecond},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tt, shown := motionTester(t, c.p)
			shown.Set(true)
			tt.Frame()
			if !tt.Animating() {
				t.Fatal("nothing plays as the element enters")
			}
			checkPlays(t, tt, "enter", c.enter)
			shown.Set(false)
			tt.Frame()
			if !tt.Animating() {
				t.Fatal("nothing plays as the element exits")
			}
			checkPlays(t, tt, "exit", c.exit)
		})
	}
}

func TestTooltipExitsFast(t *testing.T) {
	tt, shown := motionTester(t, Tooltip())
	shown.Set(true)
	tt.Frame()
	tt.Advance(time.Second)
	if tt.Animating() {
		t.Fatal("tooltip did not finish entering")
	}
	shown.Set(false)
	tt.Frame()
	checkPlays(t, tt, "exit", 100*time.Millisecond)
}

func TestDrawerComesFromItsSide(t *testing.T) {
	for _, c := range []struct {
		side   Side
		xp, yp float32
	}{{Right, 100, 0}, {Left, -100, 0}, {Bottom, 0, 100}, {Top, 0, -100}} {
		m := Drawer(c.side).Enter
		if m.XPercent != c.xp || m.YPercent != c.yp || m.Opacity != 1 {
			t.Errorf("Drawer(%v).Enter = %+v", c.side, m)
		}
	}
}

func TestTowardTurnsTheOffsetToStartAtTheAnchor(t *testing.T) {
	cases := []struct {
		side Side
		x, y float32
	}{{Bottom, 0, -6}, {Top, 0, 6}, {Right, -6, 0}, {Left, 6, 0}}
	for _, c := range cases {
		tr := Toward(Popup(), c.side)
		for name, m := range map[string]Motion{"enter": tr.Enter, "exit": tr.Exit} {
			if m.X != c.x || m.Y != c.y {
				t.Errorf("side %v %s = (%v, %v), want (%v, %v)", c.side, name, m.X, m.Y, c.x, c.y)
			}
			if m.Scale != 0.96 || !tr.Flip {
				t.Errorf("side %v %s lost scale or flip: %+v", c.side, name, m)
			}
		}
	}
	if p := Popup(); p.Enter.Y != -6 {
		t.Errorf("Toward changed the preset it was given: %+v", p.Enter)
	}
}

func TestDrawerKeepsElementOpacityDuringEntry(t *testing.T) {
	shown := ui.NewSignal(false)
	tt := ui.NewTester(func() {
		ui.Column().Style(
			s.Width(s.Fill),
			s.Height(s.Fill),
			s.Background(s.RGB(255, 255, 255)),
		).Children(func() {
			ui.Show(shown, func() {
				ui.Box().Style(
					s.Width(100),
					s.Height(100),
					s.Background(s.RGB(255, 0, 0)),
					s.Opacity(0.5),
					Drawer(Right).Attr(),
				)
			})
		})
	}, 200, 200)
	shown.Set(true)
	tt.Advance(150 * time.Millisecond)
	img := tt.Image()
	scale := img.Bounds().Dx() / 200
	mid := img.RGBAAt(95*scale, 50*scale)
	tt.Advance(500 * time.Millisecond)
	img = tt.Image()
	rest := img.RGBAAt(50*scale, 50*scale)
	diff := func(a, b uint8) int {
		if a > b {
			return int(a - b)
		}
		return int(b - a)
	}
	if mid.G < 110 || mid.B < 110 || diff(mid.R, rest.R) > 2 || diff(mid.G, rest.G) > 2 || diff(mid.B, rest.B) > 2 {
		t.Fatalf("drawer overrode element opacity during entry: mid=%+v rest=%+v", mid, rest)
	}
}

func TestCollapseSkipsAnimationUnderReduceMotion(t *testing.T) {
	shown := ui.NewSignal(false)
	tt := ui.NewTester(func() {
		ui.Column().Style(
			s.Width(s.Fill),
			s.Height(s.Fill),
			s.Background(s.RGB(255, 255, 255)),
		).Children(func() {
			ui.Show(shown, func() {
				ui.Box().Style(
					s.Width(100),
					s.Height(100),
					s.Background(s.RGB(255, 0, 0)),
					Collapse().Attr(),
				)
			})
		})
	}, 200, 200)
	tt.SetReduceMotion(true)
	shown.Set(true)
	tt.Frame()
	if tt.Animating() {
		t.Fatal("Collapse animated under ReduceMotion")
	}
	img := tt.Image()
	scale := img.Bounds().Dx() / 200
	px := img.RGBAAt(50*scale, 50*scale)
	if px.R != 255 || px.G != 0 || px.B != 0 {
		t.Fatalf("Collapse under ReduceMotion = %+v, want immediate red", px)
	}
}
