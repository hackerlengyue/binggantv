package choice

import (
	"math"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

// switchedTester centers a switch and hands back the window's root, which an
// app sets the reading direction on as applyAPTVTheme does.
func switchedTester(t *testing.T, on *ui.Signal[bool], size theme.Size) (*ui.Tester, ui.Element) {
	t.Helper()
	var root ui.Element
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		root = ui.Current().Root()
		ui.Column().Style(
			s.Width(s.Fill),
			s.Height(s.Fill),
			s.Justify(s.Center),
			s.Align(s.Center),
			s.Padding(20),
		).Children(func() {
			Switch(on, SwitchProps{Size: size, Label: "Wi-Fi"})
		})
	}, 200, 100)
	return tt, root
}

// switchThumbSpan scans the switch's middle row for the thumb and reports where
// it paints, 14 DIPs past the pill on either side too.
func switchThumbSpan(tt *ui.Tester, b ui.Rect) (lo, hi float32, found bool) {
	tk := theme.Light()
	lo, hi = math.MaxFloat32, -math.MaxFloat32
	for x := b.X - 14; x <= b.X+b.W+14; x++ {
		if testkit.Near(testkit.PixelAt(tt, 200, x, b.Y+b.H/2), tk.BgContainer) {
			found = true
			lo, hi = min(lo, x), max(hi, x)
		}
	}
	return lo, hi, found
}

// checkSwitchThumb asserts the thumb paints inside the pill, on the side dir
// puts it.
func checkSwitchThumb(t *testing.T, tt *ui.Tester, b ui.Rect, rightToLeft bool) {
	t.Helper()
	lo, hi, found := switchThumbSpan(tt, b)
	if !found {
		t.Fatalf("no thumb in %+v", b)
	}
	if lo < b.X || hi > b.X+b.W-1 {
		t.Errorf("thumb paints %v–%v, outside the pill %+v", lo, hi, b)
	}
	center := (lo + hi) / 2
	if rightToLeft && center >= b.X+b.W/2 {
		t.Errorf("right to left, the thumb centers at %v in %+v: want it at the left", center, b)
	}
	if !rightToLeft && center <= b.X+b.W/2 {
		t.Errorf("left to right, the thumb centers at %v in %+v: want it at the right", center, b)
	}
}

func TestSwitchThumbStaysInsideTheTrackOnDirectionFlips(t *testing.T) {
	for _, size := range []theme.Size{theme.Middle, theme.Small} {
		for _, flip := range []struct {
			name string
			do   func(tt *ui.Tester, root ui.Element, d ui.Direction)
		}{
			{"window", func(tt *ui.Tester, _ ui.Element, d ui.Direction) { tt.SetDirection(d) }},
			{"root", func(tt *ui.Tester, root ui.Element, d ui.Direction) {
				root.Direction(d)
				tt.Frame()
			}},
		} {
			t.Run(flip.name, func(t *testing.T) {
				on := ui.NewSignal(true)
				tt, root := switchedTester(t, on, size)
				// Settled and checked: left to right, the thumb rests at the right.
				tt.Advance(time.Second)
				checkSwitchThumb(t, tt, switchBounds(t, tt, "Wi-Fi"), false)

				// The first painted frame after the flip must put the thumb at
				// the other end: a signed offset animated across the flip would
				// start from the edge it just left, past the pill's border.
				flip.do(tt, root, ui.RightToLeft)
				checkSwitchThumb(t, tt, switchBounds(t, tt, "Wi-Fi"), true)

				// And back the other way.
				tt.Advance(time.Second)
				flip.do(tt, root, ui.LeftToRight)
				checkSwitchThumb(t, tt, switchBounds(t, tt, "Wi-Fi"), false)
			})
		}
	}
}

// checkHeldThumbInset asserts the thumb of a held switch keeps the pill's 2
// DIP inset on both sides, wherever it is in its widening and whichever way
// the track reads.
func checkHeldThumbInset(t *testing.T, tt *ui.Tester, b ui.Rect) {
	t.Helper()
	lo, hi, found := switchThumbSpan(tt, b)
	if !found {
		t.Fatalf("no thumb in %+v", b)
	}
	if lo < b.X+2 {
		t.Errorf("held thumb paints from %v in the pill %+v: %v DIPs from its start, want the 2 DIP inset", lo, b, lo-b.X)
	}
	if hi > b.X+b.W-3 {
		t.Errorf("held thumb paints to %v in the pill %+v: %v DIPs from its end, want the 2 DIP inset", hi, b, b.X+b.W-1-hi)
	}
}

// TestSwitchHeldThumbKeepsItsInsetOnDirectionFlips pins a held, checked
// switch's thumb inside the pill across a direction flip at any moment of its
// widening: its wider body must grow into the track, never through the inset
// on the side it rests against. The width and the offset have to come from one
// animated value, or their springs settle apart and the thumb pokes out.
func TestSwitchHeldThumbKeepsItsInsetOnDirectionFlips(t *testing.T) {
	for _, size := range []theme.Size{theme.Middle, theme.Small} {
		for _, flip := range []struct {
			name string
			do   func(tt *ui.Tester, root ui.Element, d ui.Direction)
		}{
			{"window", func(tt *ui.Tester, _ ui.Element, d ui.Direction) { tt.SetDirection(d) }},
			{"root", func(tt *ui.Tester, root ui.Element, d ui.Direction) {
				root.Direction(d)
				tt.Frame()
			}},
		} {
			t.Run(flip.name, func(t *testing.T) {
				on := ui.NewSignal(true)
				tt, root := switchedTester(t, on, size)
				tt.Advance(time.Second)
				b := switchBounds(t, tt, "Wi-Fi")
				// Hold the switch down: its thumb starts widening in place.
				tt.PressButton(ui.Point{X: b.X + b.W/2, Y: b.Y + b.H/2}, 0, 1)
				// Flip on the frame the widening starts, and follow every frame
				// of it: the springs may settle apart, the inset may not.
				flip.do(tt, root, ui.RightToLeft)
				checkHeldThumbInset(t, tt, b)
				for range 12 {
					tt.Frame()
					checkHeldThumbInset(t, tt, b)
				}
				tt.Advance(time.Second)
				checkHeldThumbInset(t, tt, b)

				// And back while still held.
				flip.do(tt, root, ui.LeftToRight)
				checkHeldThumbInset(t, tt, b)
				for range 12 {
					tt.Frame()
					checkHeldThumbInset(t, tt, b)
				}
				tt.Advance(time.Second)
				checkHeldThumbInset(t, tt, b)
			})
		}
	}

	// Held while the track already reads right to left: the thumb widens the
	// other way, toward the right.
	on := ui.NewSignal(true)
	tt, _ := switchedTester(t, on, theme.Middle)
	tt.SetDirection(ui.RightToLeft)
	tt.Advance(time.Second)
	b := switchBounds(t, tt, "Wi-Fi")
	tt.PressButton(ui.Point{X: b.X + b.W/2, Y: b.Y + b.H/2}, 0, 1)
	for range 12 {
		tt.Frame()
		checkHeldThumbInset(t, tt, b)
	}
	tt.Advance(time.Second)
	checkHeldThumbInset(t, tt, b)
}

func switchBounds(t *testing.T, tt *ui.Tester, name string) ui.Rect {
	t.Helper()
	info, ok := tt.AccessByRole(ui.RoleSwitch, name)
	if !ok {
		t.Fatalf("no switch named %q in %+v", name, tt.AccessAll())
	}
	return info.Bounds
}

func TestSwitchSizes(t *testing.T) {
	for _, c := range []struct {
		size theme.Size
		w, h float32
	}{{theme.Middle, 36, 22}, {theme.Small, 28, 16}} {
		on := ui.NewSignal(false)
		tt := testkit.NewTester(t, testkit.Centered(func() {
			Switch(on, SwitchProps{Size: c.size, Label: "Wi-Fi"})
		}), 200, 100)
		if b := switchBounds(t, tt, "Wi-Fi"); b.W != c.w || b.H != c.h {
			t.Errorf("size %v = %vx%v, want %vx%v", c.size, b.W, b.H, c.w, c.h)
		}
	}
}

func TestSwitchTogglesTrackAndThumb(t *testing.T) {
	tk := theme.Light()
	on := ui.NewSignal(false)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Switch(on, SwitchProps{Label: "Wi-Fi"})
	}), 200, 100)
	b := switchBounds(t, tt, "Wi-Fi")
	right := func() s.Color { return testkit.PixelAt(tt, 200, b.X+b.W-6, b.Y+b.H/2) }
	left := func() s.Color { return testkit.PixelAt(tt, 200, b.X+6, b.Y+b.H/2) }
	if got := left(); !testkit.Near(got, tk.BgContainer) {
		t.Errorf("off: thumb side = %+v, want BgContainer thumb", got)
	}
	if got, want := right(), testkit.Over(tk.BgLayout, tk.FillSecondary); !testkit.Near(got, want) {
		t.Errorf("off: track = %+v, want FillSecondary over BgLayout %+v", got, want)
	}
	tt.ClickAt(ui.Point{X: b.X + b.W/2, Y: b.Y + b.H/2})
	tt.MoveTo(ui.Point{})
	tt.Advance(time.Second)
	tt.Frame()
	if !on.Get() {
		t.Fatal("click did not turn the switch on")
	}
	if got := right(); !testkit.Near(got, tk.BgContainer) {
		t.Errorf("on: thumb side = %+v, want BgContainer thumb", got)
	}
	if got := left(); !testkit.Near(got, tk.Primary) {
		t.Errorf("on: track = %+v, want Primary %+v", got, tk.Primary)
	}
}

func TestSwitchLabelTextAndOnChange(t *testing.T) {
	on := ui.NewSignal(false)
	name := ui.NewSignal("Wi-Fi")
	changes := 0
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Switch(on, SwitchProps{LabelText: name.Get}).OnChange(func() { changes++ })
	}), 200, 100)
	tt.Frame()
	if _, ok := tt.AccessByRole(ui.RoleSwitch, "Wi-Fi"); !ok {
		t.Fatalf("no switch named Wi-Fi in %+v", tt.AccessAll())
	}
	name.Set("Bluetooth")
	tt.Frame()
	b := switchBounds(t, tt, "Bluetooth")

	// The app's own writes do not run OnChange.
	on.Set(true)
	tt.Frame()
	if changes != 0 {
		t.Errorf("programmatic Set ran OnChange %d times", changes)
	}
	if _, ok := tt.AccessByRole(ui.RoleSwitch, "Bluetooth"); !ok {
		t.Fatal("renamed switch lost its accessible name")
	}

	// The user's click does, and turns the switch off.
	tt.ClickAt(ui.Point{X: b.X + b.W/2, Y: b.Y + b.H/2})
	tt.Advance(time.Second)
	tt.Frame()
	if changes != 1 {
		t.Errorf("click ran OnChange %d times, want 1", changes)
	}
	if on.Get() {
		t.Error("click did not turn the switch off")
	}
}

func TestSwitchRightToLeftMirrorsTheThumb(t *testing.T) {
	tk := theme.Light()
	on := ui.NewSignal(false)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Switch(on, SwitchProps{Label: "Wi-Fi"})
	}), 200, 100)
	b := switchBounds(t, tt, "Wi-Fi")
	left := func() s.Color { return testkit.PixelAt(tt, 200, b.X+6, b.Y+b.H/2) }
	right := func() s.Color { return testkit.PixelAt(tt, 200, b.X+b.W-6, b.Y+b.H/2) }

	// Left to right, off: the thumb is at the start, the left.
	if got := left(); !testkit.Near(got, tk.BgContainer) {
		t.Fatalf("ltr off: left = %+v, want BgContainer thumb", got)
	}

	// Turned on, the thumb moves to the end: the right left to right, the left right to left.
	tt.ClickAt(ui.Point{X: b.X + b.W/2, Y: b.Y + b.H/2})
	tt.MoveTo(ui.Point{})
	tt.Advance(time.Second)
	if !on.Get() {
		t.Fatal("click did not turn the switch on")
	}
	if got := right(); !testkit.Near(got, tk.BgContainer) {
		t.Fatalf("ltr on: right = %+v, want BgContainer thumb", got)
	}
	if got := left(); !testkit.Near(got, tk.Primary) {
		t.Fatalf("ltr on: left = %+v, want Primary track", got)
	}

	// Right to left, on: the thumb is at the end, the left; the fill is at the right.
	tt.SetDirection(ui.RightToLeft)
	tt.Advance(time.Second)
	b = switchBounds(t, tt, "Wi-Fi")
	left = func() s.Color { return testkit.PixelAt(tt, 200, b.X+6, b.Y+b.H/2) }
	right = func() s.Color { return testkit.PixelAt(tt, 200, b.X+b.W-6, b.Y+b.H/2) }
	if got := left(); !testkit.Near(got, tk.BgContainer) {
		t.Errorf("rtl on: left = %+v, want BgContainer thumb", got)
	}
	if got := right(); !testkit.Near(got, tk.Primary) {
		t.Errorf("rtl on: right = %+v, want Primary track", got)
	}

	// Off again, right to left: the thumb goes back to the start, the right.
	tt.ClickAt(ui.Point{X: b.X + b.W/2, Y: b.Y + b.H/2})
	tt.MoveTo(ui.Point{})
	tt.Advance(time.Second)
	if on.Get() {
		t.Fatal("click did not turn the switch off")
	}
	if got := right(); !testkit.Near(got, tk.BgContainer) {
		t.Errorf("rtl off: right = %+v, want BgContainer thumb", got)
	}
	if got, want := left(), testkit.Over(tk.BgLayout, tk.FillSecondary); !testkit.Near(got, want) {
		t.Errorf("rtl off: left = %+v, want FillSecondary over BgLayout %+v", got, want)
	}
}

func TestSwitchDisabledCursor(t *testing.T) {
	on := ui.NewSignal(false)
	disabled := ui.NewSignal(true)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Switch(on, SwitchProps{Label: "Wi-Fi"}).Disabled(disabled)
	}), 200, 100)
	b := switchBounds(t, tt, "Wi-Fi")
	tt.MoveTo(ui.Point{X: b.X + b.W/2, Y: b.Y + b.H/2})
	tt.Frame()
	if got := tt.Cursor(); got != s.CursorNotAllowed {
		t.Errorf("disabled switch cursor = %v, want CursorNotAllowed", got)
	}
}
