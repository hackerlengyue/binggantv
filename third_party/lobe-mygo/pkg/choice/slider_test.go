package choice

import (
	"math"
	"testing"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func sliderTester(t *testing.T, v *ui.Signal[float64], p SliderProps, extra func(ui.Element)) *ui.Tester {
	t.Helper()
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(40, 50), s.Width(300)).Children(func() {
			sl := Slider(v, p).Label("volume")
			if extra != nil {
				extra(sl)
			}
		})
	}, 300, 100)
}

// sliderPoint is the point at frac across the slider's track, as its drag and clicks take it.
func sliderPoint(r ui.Rect, frac float32) ui.Point {
	return ui.Point{X: r.X + thumbW/2 + (r.W-thumbW)*frac, Y: r.Y + r.H/2}
}

func TestSliderClickSetsValue(t *testing.T) {
	v := ui.NewSignal(20.0)
	tt := sliderTester(t, v, SliderProps{}, nil)
	info, ok := tt.AccessByRole(ui.RoleSlider, "volume")
	if !ok {
		t.Fatal("no slider")
	}
	r := info.Bounds
	tt.ClickAt(sliderPoint(r, 0.75))
	tt.Frame()
	if math.Abs(v.Get()-75) > 1.5 {
		t.Errorf("value %v after clicking at 75%%, want 75", v.Get())
	}
}

func TestSliderStepSnaps(t *testing.T) {
	v := ui.NewSignal(0.0)
	tt := sliderTester(t, v, SliderProps{Max: 10, Step: 5}, nil)
	info, _ := tt.AccessByRole(ui.RoleSlider, "volume")
	tt.ClickAt(sliderPoint(info.Bounds, 0.6))
	tt.Frame()
	if v.Get() != 5 {
		t.Errorf("value %v after clicking at 60%% of 0–10 in steps of 5, want 5", v.Get())
	}
}

func TestSliderDrawsTrackFillAndThumb(t *testing.T) {
	tk := theme.Light()
	v := ui.NewSignal(50.0)
	tt := sliderTester(t, v, SliderProps{}, nil)
	info, _ := tt.AccessByRole(ui.RoleSlider, "volume")
	r := info.Bounds
	cy := r.Y + r.H/2
	if got := testkit.PixelAt(tt, 300, r.X+r.W*0.25, cy); !testkit.Near(got, tk.Primary) {
		t.Errorf("track before the thumb %+v, want Primary", got)
	}
	if got := testkit.PixelAt(tt, 300, r.X+r.W*0.8, cy); !testkit.Near(got, testkit.Over(tk.BgLayout, tk.FillSecondary)) {
		t.Errorf("track after the thumb %+v, want FillSecondary", got)
	}
	if got := testkit.PixelAt(tt, 300, r.X+r.W/2, cy-6); !testkit.Near(got, tk.Primary) {
		t.Errorf("thumb 6 DIPs above the track %+v, want the 16 DIP tall Primary thumb", got)
	}
}

func TestSliderStepBoundsKeyboardDragAndOnChange(t *testing.T) {
	v := ui.NewSignal(0.0)
	var changes []float64
	tt := sliderTester(t, v, SliderProps{Min: 0, Max: 10, Step: 5}, func(sl ui.Element) {
		sl.OnChange(func() { changes = append(changes, v.Get()) })
	})
	info, ok := tt.AccessByRole(ui.RoleSlider, "volume")
	if !ok {
		t.Fatal("no slider")
	}
	if info.Min != 0 || info.Max != 10 || info.Step != 5 {
		t.Errorf("slider range %v–%v step %v, want 0–10 step 5", info.Min, info.Max, info.Step)
	}
	r := info.Bounds

	// The app's own writes do not run OnChange.
	v.Set(5)
	tt.Frame()
	if len(changes) != 0 {
		t.Fatalf("programmatic Set ran OnChange: %v", changes)
	}

	// A right click does not drag the slider.
	tt.RightClickAt(sliderPoint(r, 0.8))
	tt.Frame()
	if v.Get() != 5 || len(changes) != 0 {
		t.Errorf("right click moved the slider to %v (changes %v)", v.Get(), changes)
	}

	// A click snaps to the step and reports the user's change.
	tt.ClickAt(sliderPoint(r, 0.8))
	tt.Frame()
	if v.Get() != 10 {
		t.Fatalf("value %v after clicking at 80%%, want 10", v.Get())
	}
	if len(changes) != 1 || changes[0] != 10 {
		t.Errorf("changes %v after clicking, want [10]", changes)
	}

	// The arrows step it, Home and End go to the ends.
	tt.Key(0, ui.KeyLeft)
	tt.Frame()
	if v.Get() != 5 {
		t.Errorf("value %v after Left, want 5", v.Get())
	}
	tt.Key(0, ui.KeyEnd)
	tt.Frame()
	if v.Get() != 10 {
		t.Errorf("value %v after End, want 10", v.Get())
	}
	tt.Key(0, ui.KeyHome)
	tt.Frame()
	if v.Get() != 0 {
		t.Errorf("value %v after Home, want 0", v.Get())
	}

	// A drag reads the same bound signal as it goes.
	tt.Drag(sliderPoint(r, 0.1), sliderPoint(r, 0.5))
	tt.Frame()
	if v.Get() != 5 {
		t.Errorf("value %v after dragging to 50%%, want 5", v.Get())
	}
	if len(changes) == 0 || changes[len(changes)-1] != 5 {
		t.Errorf("changes %v after dragging, want the last 5", changes)
	}
}
