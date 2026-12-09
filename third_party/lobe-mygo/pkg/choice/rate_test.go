package choice

import (
	"testing"
	"time"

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

// rtlStar returns the point at frac across star i, counted from the right, as a right-to-left
// row lays them.
func rtlStar(info ui.AccessInfo, i int, at float32) ui.Point {
	return ui.Point{X: info.Bounds.X + info.Bounds.W - float32(i)*30 - 20*(1-at), Y: info.Bounds.Y + 10}
}

func TestRateRightToLeftMirrorsClicksAndFill(t *testing.T) {
	tk := theme.Light()
	v := ui.NewSignal(0.0)
	tt := rateTester(t, v, RateProps{})
	tt.SetDirection(ui.RightToLeft)
	tt.Advance(time.Second)
	info, ok := tt.AccessByRole(ui.RoleSlider, "rating")
	if !ok {
		t.Fatal("no rate")
	}

	// The rightmost star is the first: clicking it rates 1.
	tt.ClickAt(rtlStar(info, 0, 0.3))
	tt.Frame()
	if v.Get() != 1 {
		t.Errorf("value %v after clicking the rightmost star, want 1", v.Get())
	}
	// The leftmost is the fifth.
	tt.ClickAt(rtlStar(info, 4, 0.7))
	tt.Frame()
	if v.Get() != 5 {
		t.Errorf("value %v after clicking the leftmost star, want 5", v.Get())
	}

	// Two stars fill from the right, with the pointer off the rating.
	tt.MoveTo(ui.Point{})
	tt.Frame()
	v.Set(2)
	tt.Frame()
	filled := func(i int) s.Color {
		p := rtlStar(info, i, 0.5)
		return testkit.PixelAt(tt, 300, p.X, p.Y)
	}
	if got := filled(1); !testkit.Near(got, tk.Warning) {
		t.Errorf("second star from the right = %+v, want Warning", got)
	}
	if got := filled(3); testkit.Near(got, tk.Warning) {
		t.Errorf("fourth star from the right = %+v, filled at 2", got)
	}

	// Hovering previews from the same side, without changing the value.
	tt.MoveTo(rtlStar(info, 4, 0.5))
	tt.Frame()
	if got := filled(4); !testkit.Near(got, tk.Warning) {
		t.Errorf("leftmost star under the pointer = %+v, want the preview fill", got)
	}
	if v.Get() != 2 {
		t.Errorf("hovering changed the value to %v", v.Get())
	}
}

func TestRateRightToLeftHalfAndKeys(t *testing.T) {
	v := ui.NewSignal(0.0)
	tt := rateTester(t, v, RateProps{AllowHalf: true})
	tt.SetDirection(ui.RightToLeft)
	tt.Advance(time.Second)
	info, _ := tt.AccessByRole(ui.RoleSlider, "rating")

	// The half of the first, rightmost star toward its start, the right, is half a star.
	tt.ClickAt(rtlStar(info, 0, 0.8))
	tt.Frame()
	if v.Get() != 0.5 {
		t.Errorf("value %v after clicking the right half of the rightmost star, want 0.5", v.Get())
	}

	// The arrows point along the line: Left raises the value.
	tt.ClickAt(rtlStar(info, 2, 0.2))
	tt.Frame()
	if v.Get() != 3 {
		t.Fatalf("value %v after clicking the third star, want 3", v.Get())
	}
	tt.Key(0, ui.KeyLeft)
	tt.Frame()
	if v.Get() != 3.5 {
		t.Errorf("value %v after Left right to left, want 3.5", v.Get())
	}
	tt.Key(0, ui.KeyRight)
	tt.Frame()
	if v.Get() != 3 {
		t.Errorf("value %v after Right right to left, want 3", v.Get())
	}
}

// TestRateFollowsRootDirectionOverride keeps the window left to right and sets
// the direction on the root alone, as applyAPTVTheme does: the stars, the hit
// test and the arrows must all read it right to left.
func TestRateFollowsRootDirectionOverride(t *testing.T) {
	v := ui.NewSignal(0.0)
	var root ui.Element
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		root = ui.Current().Root()
		ui.Column().Style(s.Padding(20)).Children(func() {
			Rate(v, RateProps{AllowHalf: true}).Label("rating")
		})
	}, 300, 100)
	root.Direction(ui.RightToLeft)
	tt.Frame()

	info, ok := tt.AccessByRole(ui.RoleSlider, "rating")
	if !ok {
		t.Fatal("no rating")
	}
	b := info.Bounds
	// Right to left, the first star is the rightmost: the right half of it is
	// half a star, not five.
	tt.ClickAt(ui.Point{X: b.X + b.W - 2, Y: b.Y + 10})
	tt.Frame()
	if v.Get() != 0.5 {
		t.Fatalf("right half of the rightmost star set %v, want 0.5", v.Get())
	}

	// The arrows point along the line: left raises the value.
	v.Set(2)
	tt.Frame()
	tt.Key(0, ui.KeyLeft)
	tt.Frame()
	if got := v.Get(); got != 2.5 {
		t.Errorf("Left changed 2 to %v, want 2.5", got)
	}
}

func TestRateDisabledCursorAndSingleDim(t *testing.T) {
	v := ui.NewSignal(3.0)
	disabled := ui.NewSignal(true)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Rate(v, RateProps{}).Label("rating").Disabled(disabled)
	}), 300, 100)
	info, ok := tt.AccessByRole(ui.RoleSlider, "rating")
	if !ok {
		t.Fatal("no rating")
	}
	tt.MoveTo(ui.Point{X: info.Bounds.X + 10, Y: info.Bounds.Y + 10})
	tt.Frame()
	if got := tt.Cursor(); got != s.CursorNotAllowed {
		t.Errorf("disabled rate cursor = %v, want CursorNotAllowed", got)
	}
}
