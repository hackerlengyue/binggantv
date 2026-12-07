package choice

import (
	"testing"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func rateTester(t *testing.T, v *ui.Signal[float64], p RateProps) *ui.Tester {
	t.Helper()
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() { Rate(v, p).Label("rating") })
	}, 300, 100)
}

func star(tt *ui.Tester, i int, at float32) ui.Point {
	info, _ := tt.AccessByRole(ui.RoleSlider, "rating")
	return ui.Point{X: info.Bounds.X + float32(i)*30 + 20*at, Y: info.Bounds.Y + 10}
}

func TestRateClicksSetValue(t *testing.T) {
	v := ui.NewSignal(0.0)
	tt := rateTester(t, v, RateProps{})
	if info, ok := tt.AccessByRole(ui.RoleSlider, "rating"); !ok || info.Bounds.W != 5*20+4*10 {
		t.Fatalf("rate %+v, want five 20 DIP stars 10 apart", info)
	}
	tt.ClickAt(star(tt, 3, 0.3))
	tt.Frame()
	if v.Get() != 4 {
		t.Errorf("value %v after clicking the 4th star, want 4", v.Get())
	}
	v = ui.NewSignal(0.0)
	tt = rateTester(t, v, RateProps{AllowHalf: true})
	tt.ClickAt(star(tt, 2, 0.3))
	tt.Frame()
	if v.Get() != 2.5 {
		t.Errorf("half: value %v after clicking the left half of the 3rd star, want 2.5", v.Get())
	}
}

func TestRateFillsStarsAndPreviewsOnHover(t *testing.T) {
	tk := theme.Light()
	v := ui.NewSignal(2.0)
	tt := rateTester(t, v, RateProps{})
	if got := starPixel(tt, 1, 0.5); !testkit.Near(got, tk.Warning) {
		t.Errorf("2nd star %+v, want Warning", got)
	}
	if got := starPixel(tt, 3, 0.5); testkit.Near(got, tk.Warning) {
		t.Error("4th star filled at 2")
	}
	tt.MoveTo(star(tt, 3, 0.5))
	tt.Frame()
	if got := starPixel(tt, 3, 0.5); !testkit.Near(got, tk.Warning) {
		t.Errorf("4th star under the pointer %+v, want the preview fill", got)
	}
	if v.Get() != 2 {
		t.Errorf("hovering changed the value to %v", v.Get())
	}
}

func starPixel(tt *ui.Tester, i int, at float32) s.Color {
	p := star(tt, i, at)
	return testkit.PixelAt(tt, 300, p.X, p.Y)
}

func TestRateKeys(t *testing.T) {
	v := ui.NewSignal(3.0)
	tt := rateTester(t, v, RateProps{})
	tt.ClickAt(star(tt, 2, 0.5))
	tt.Key(0, ui.KeyRight)
	tt.Frame()
	if v.Get() != 4 {
		t.Errorf("value %v after Right, want 4", v.Get())
	}
	tt.Key(0, ui.KeyHome)
	tt.Frame()
	if v.Get() != 0 {
		t.Errorf("value %v after Home, want 0", v.Get())
	}
}

func TestRateDisabledHoldsItsValue(t *testing.T) {
	v := ui.NewSignal(2.0)
	tt := rateTester(t, v, RateProps{Disabled: true})
	if info, ok := tt.AccessByRole(ui.RoleSlider, "rating"); !ok || !info.Disabled {
		t.Errorf("disabled rate %+v, want it disabled", info)
	}
	tt.ClickAt(star(tt, 3, 0.5))
	tt.Frame()
	if v.Get() != 2 {
		t.Errorf("value %v after clicking a disabled rate, want 2", v.Get())
	}
}
