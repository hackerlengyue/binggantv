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

func TestSliderRightToLeftReadsAndPaintsFromTheRight(t *testing.T) {
	tk := theme.Light()
	v := ui.NewSignal(25.0)
	tt := sliderTester(t, v, SliderProps{}, nil)
	tt.SetDirection(ui.RightToLeft)
	tt.Advance(time.Second)
	info, ok := tt.AccessByRole(ui.RoleSlider, "volume")
	if !ok {
		t.Fatal("no slider")
	}
	r := info.Bounds
	cy := r.Y + r.H/2

	// The value fills from the right, and its thumb is there: 25% leaves the left three quarters
	// as track.
	if got := testkit.PixelAt(tt, 300, r.X+r.W*0.85, cy); !testkit.Near(got, tk.Primary) {
		t.Errorf("right-to-left: track at 85%% = %+v, want Primary", got)
	}
	if got := testkit.PixelAt(tt, 300, r.X+r.W*0.15, cy); !testkit.Near(got, testkit.Over(tk.BgLayout, tk.FillSecondary)) {
		t.Errorf("right-to-left: track at 15%% = %+v, want FillSecondary", got)
	}
	if got := testkit.PixelAt(tt, 300, r.X+r.W*0.75, cy-6); !testkit.Near(got, tk.Primary) {
		t.Errorf("right-to-left: thumb at 75%% from the left = %+v, want Primary", got)
	}

	// A click at 10% from the left is 90% along a track that starts at the right.
	tt.ClickAt(sliderPoint(r, 0.1))
	tt.Frame()
	if math.Abs(v.Get()-90) > 1.5 {
		t.Errorf("value %v after clicking 10%% from the left, want 90", v.Get())
	}
	// The right arrow lowers it right to left, as SliderBase has it.
	tt.Key(0, ui.KeyRight)
	tt.Frame()
	if v.Get() >= 90 {
		t.Errorf("value %v after Right right to left, want less than 90", v.Get())
	}
}

// TestSliderFollowsRootDirectionOverride keeps the window left to right, as
// lobe_theme's applyAPTVTheme does, and sets the direction on the root alone:
// SliderBase reads its pointer right to left from there, so the paint must
// follow it rather than the window's direction.
func TestSliderFollowsRootDirectionOverride(t *testing.T) {
	tk := theme.Light()
	v := ui.NewSignal(25.0)
	var root ui.Element
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		root = ui.Current().Root()
		ui.Column().Style(s.Padding(40, 50), s.Width(300)).Children(func() {
			Slider(v, SliderProps{}).Label("volume")
		})
	}, 300, 100)
	root.Direction(ui.RightToLeft)
	tt.Frame()

	info, ok := tt.AccessByRole(ui.RoleSlider, "volume")
	if !ok {
		t.Fatal("no slider")
	}
	r := info.Bounds
	cy := r.Y + r.H/2
	if got := testkit.PixelAt(tt, 300, r.X+r.W*0.85, cy); !testkit.Near(got, tk.Primary) {
		t.Errorf("root right to left: track at 85%% = %+v, want Primary", got)
	}
	if got := testkit.PixelAt(tt, 300, r.X+r.W*0.15, cy); !testkit.Near(got, testkit.Over(tk.BgLayout, tk.FillSecondary)) {
		t.Errorf("root right to left: track at 15%% = %+v, want FillSecondary", got)
	}
	if got := testkit.PixelAt(tt, 300, r.X+r.W*0.75, cy-6); !testkit.Near(got, tk.Primary) {
		t.Errorf("root right to left: thumb at 75%% from the left = %+v, want Primary", got)
	}

	// SliderBase itself reads that direction: a click at 10% from the left is
	// 90% along the track.
	tt.ClickAt(sliderPoint(r, 0.1))
	tt.Frame()
	if math.Abs(v.Get()-90) > 1.5 {
		t.Errorf("value %v after clicking 10%% from the left, want 90", v.Get())
	}

	// Back to left to right, live: the paint follows.
	root.Direction(ui.LeftToRight)
	v.Set(25)
	tt.Frame()
	if got := testkit.PixelAt(tt, 300, r.X+r.W*0.15, cy); !testkit.Near(got, tk.Primary) {
		t.Errorf("left to right again: track at 15%% = %+v, want Primary", got)
	}
}

func TestSliderDynamicDisabledNoDoubleDimAndCursor(t *testing.T) {
	tk := theme.Light()
	v := ui.NewSignal(50.0)
	disabled := ui.NewSignal(false)
	tt := sliderTester(t, v, SliderProps{}, func(sl ui.Element) {
		sl.Disabled(disabled)
	})
	info, _ := tt.AccessByRole(ui.RoleSlider, "volume")
	r := info.Bounds
	cy := r.Y + r.H/2
	if got := testkit.PixelAt(tt, 300, r.X+r.W*0.25, cy); !testkit.Near(got, tk.Primary) {
		t.Fatalf("enabled track fill = %+v, want Primary %+v", got, tk.Primary)
	}

	disabled.Set(true)
	tt.Frame()
	tt.MoveTo(ui.Point{X: r.X + r.W*0.25, Y: cy})
	tt.Frame()
	if got := tt.Cursor(); got != s.CursorNotAllowed {
		t.Errorf("disabled slider cursor = %v, want CursorNotAllowed", got)
	}
	wantFill := testkit.Over(tk.BgLayout, tk.TextQuaternary)
	if got := testkit.PixelAt(tt, 300, r.X+r.W*0.25, cy); !testkit.Near(got, wantFill) {
		t.Errorf("disabled track fill = %+v, want single-dimmed TextQuaternary over BgLayout %+v", got, wantFill)
	}
}

func TestSliderScopedTokensSurviveInactiveWindow(t *testing.T) {
	winCfg := theme.NewConfig(*theme.Light(), *theme.Dark())
	customPrimary := s.RGB(210, 40, 120)
	scoped := ui.NewSignal(true)
	v := ui.NewSignal(50.0)
	derived := theme.DeriveTheme(winCfg.Theme(false), func(th *ui.Theme, tk *theme.Tokens) {
		tk.Primary = customPrimary
		th.Accent = customPrimary
	})
	tt := testkit.NewTester(t, func() {
		winCfg.Apply()
		theme.Scope(func() *ui.Theme {
			if scoped.Get() {
				return derived
			}
			return winCfg.Theme(false)
		}).Children(func() {
			ui.Column().Style(s.Padding(40, 50), s.Width(300)).Children(func() {
				Slider(v, SliderProps{}).Label("volume")
			})
		})
	}, 300, 100)
	info, _ := tt.AccessByRole(ui.RoleSlider, "volume")
	r := info.Bounds
	cy := r.Y + r.H/2
	if got := testkit.PixelAt(tt, 300, r.X+r.W*0.25, cy); !testkit.Near(got, customPrimary) {
		t.Fatalf("scoped slider fill = %+v, want %+v", got, customPrimary)
	}
	tt.SetWindowActive(false)
	tt.Frame()
	if got := testkit.PixelAt(tt, 300, r.X+r.W*0.25, cy); !testkit.Near(got, customPrimary) {
		t.Errorf("inactive scoped slider fill = %+v, want %+v", got, customPrimary)
	}
	scoped.Set(false)
	tt.Frame()
	if got := testkit.PixelAt(tt, 300, r.X+r.W*0.25, cy); !testkit.Near(got, theme.Light().Primary) {
		t.Errorf("unscoped slider fill = %+v, want Light Primary %+v", got, theme.Light().Primary)
	}
}
