package choice

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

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
