package action

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

var periods = []string{"Day", "Week", "Month"}

func segment(t *testing.T, tt *ui.Tester, name string) ui.Rect {
	t.Helper()
	info, ok := tt.AccessByRole(ui.RoleRadio, name)
	if !ok {
		t.Fatalf("no segment named %s; texts %q", name, tt.Texts())
	}
	return info.Bounds
}

func TestSegmentedItemHeights(t *testing.T) {
	for _, c := range []struct {
		size theme.Size
		want float32
	}{{theme.Small, 26}, {theme.Middle, 32}, {theme.Large, 36}} {
		selected := ui.NewSignal(0)
		tt := testkit.NewTester(t, testkit.Centered(func() {
			Segmented(selected, periods, SegmentedProps{Size: c.size})
		}), 400, 120)
		if got := segment(t, tt, "Week").H; got != c.want {
			t.Errorf("size %v item height = %v, want %v", c.size, got, c.want)
		}
	}
}

func TestSegmentedIndicatorFollowsSelection(t *testing.T) {
	tk := theme.Light()
	selected := ui.NewSignal(0)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Segmented(selected, periods, SegmentedProps{})
	}), 400, 120)
	tt.Advance(time.Second)
	week := segment(t, tt, "Week")
	day := segment(t, tt, "Day")
	edge := func(r ui.Rect) s.Color { return testkit.PixelAt(tt, 400, r.X+3, r.Y+r.H/2) }
	if got := edge(day); !testkit.Near(got, tk.BgElevated) {
		t.Errorf("selected Day = %+v, want BgElevated indicator %+v", got, tk.BgElevated)
	}
	if got := edge(week); testkit.Near(got, tk.BgElevated) {
		t.Errorf("unselected Week already shows the indicator")
	}
	if err := tt.Click("Week"); err != nil {
		t.Fatal(err)
	}
	tt.MoveTo(ui.Point{})
	tt.Advance(time.Second)
	if selected.Peek() != 1 {
		t.Fatalf("selected = %d after clicking Week", selected.Peek())
	}
	if got := edge(week); !testkit.Near(got, tk.BgElevated) {
		t.Errorf("selected Week = %+v, want BgElevated indicator", got)
	}
	if got := edge(day); testkit.Near(got, tk.BgElevated) {
		t.Errorf("Day still shows the indicator after Week was chosen")
	}
}

func TestSegmentedBlockStretches(t *testing.T) {
	selected := ui.NewSignal(0)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Segmented(selected, periods, SegmentedProps{Block: true})
	}), 400, 120)
	day, month := segment(t, tt, "Day"), segment(t, tt, "Month")
	if day.W != month.W {
		t.Errorf("block items differ in width: Day %v, Month %v", day.W, month.W)
	}
}

func TestSegmentedIndicatorSlides(t *testing.T) {
	selected := ui.NewSignal(0)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Segmented(selected, periods, SegmentedProps{})
	}), 400, 120)
	tt.Advance(time.Second)
	day, week := segment(t, tt, "Day"), segment(t, tt, "Week")
	gap := testkit.PixelAt(tt, 400, day.X+day.W+2, day.Y+day.H/2)
	tt.ClickAt(ui.Point{X: week.X + week.W/2, Y: week.Y + week.H/2})
	tt.MoveTo(ui.Point{})
	tt.Advance(100 * time.Millisecond)
	mid := testkit.PixelAt(tt, 400, day.X+day.W+2, day.Y+day.H/2)
	if mid == gap {
		t.Error("the gap between Day and Week never shows the indicator: it jumped instead of sliding")
	}
}

func TestSegmentedSelectedLabelShowsOverIndicator(t *testing.T) {
	for _, v := range []SegmentedVariant{SegmentedFilled, SegmentedOutlined} {
		selected := ui.NewSignal(0)
		tt := testkit.NewTester(t, testkit.Centered(func() {
			Segmented(selected, periods, SegmentedProps{Variant: v})
		}), 400, 120)
		day := segment(t, tt, "Day")
		darkest := 255
		for x := day.X; x < day.X+day.W; x++ {
			px := testkit.PixelAt(tt, 400, x, day.Y+day.H/2)
			darkest = min(darkest, int(px.R))
		}
		if darkest > 120 {
			t.Errorf("variant %v: the selected label is hidden (darkest pixel %d)", v, darkest)
		}
	}
}

func TestSegmentedLabelAtNamesTheOptions(t *testing.T) {
	selected := ui.NewSignal(0)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Segmented(selected, periods, SegmentedProps{
			LabelAt: func(i int) string { return []string{"日", "周", "月"}[i] },
		})
	}), 400, 120)
	if _, ok := tt.AccessByRole(ui.RoleRadio, "周"); !ok {
		t.Fatalf("LabelAt labels not shown: %q", tt.Texts())
	}
	if err := tt.Click("周"); err != nil {
		t.Fatal(err)
	}
	if selected.Peek() != 1 {
		t.Errorf("selected = %d after clicking the second option", selected.Peek())
	}
}

func TestSegmentedKeyboardChooses(t *testing.T) {
	selected := ui.NewSignal(0)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Segmented(selected, periods, SegmentedProps{})
	}), 400, 120)
	tt.Advance(time.Second)
	if err := tt.Focus("Day"); err != nil {
		t.Fatal(err)
	}
	tt.Key(0, ui.KeyRight)
	if selected.Peek() != 1 {
		t.Errorf("selected = %d after Right, want 1", selected.Peek())
	}
	tt.Key(0, ui.KeyEnd)
	if selected.Peek() != 2 {
		t.Errorf("selected = %d after End, want 2", selected.Peek())
	}
}

func TestSegmentedLabelAtReactsToSignalUpdates(t *testing.T) {
	selected := ui.NewSignal(0)
	first := ui.NewSignal("Day")
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Segmented(selected, []string{"day", "week"}, SegmentedProps{
			LabelAt: func(i int) string {
				if i == 0 {
					return first.Get()
				}
				return "Week"
			},
		})
	}), 400, 120)
	if !tt.HasText("Day") {
		t.Fatalf("initial label missing: %q", tt.Texts())
	}
	first.Set("Today and tomorrow")
	tt.Frame()
	if !tt.HasText("Today and tomorrow") {
		t.Fatalf("LabelAt did not update reactively: %q", tt.Texts())
	}
}

func TestSegmentedBlockCentersLabels(t *testing.T) {
	selected := ui.NewSignal(0)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Padding(16)).Children(func() {
			Segmented(selected, []string{"Short", "Longer option"}, SegmentedProps{Block: true})
		})
	}, 400, 120)
	tt.Advance(time.Second)
	seg, ok := tt.AccessByRole(ui.RoleRadio, "Short")
	if !ok {
		t.Fatalf("Short radio not found")
	}
	lbl, ok := tt.Find("Short")
	if !ok {
		t.Fatalf("Short text not found")
	}
	segCenter := seg.Bounds.X + seg.Bounds.W/2
	lblCenter := lbl.X + lbl.W/2
	if d := segCenter - lblCenter; d < -2 || d > 2 {
		t.Fatalf("Short label center = %.1f, segment center = %.1f (want centered)", lblCenter, segCenter)
	}
}

func TestSegmentedClampsOutOfRangeSelection(t *testing.T) {
	selected := ui.NewSignal(99)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Segmented(selected, []string{"One", "Two"}, SegmentedProps{})
	}), 400, 120)
	tt.Advance(time.Second)
	if selected.Peek() != 1 {
		t.Fatalf("selected = %d, want clamped 1", selected.Peek())
	}
	two, ok := tt.AccessByRole(ui.RoleRadio, "Two")
	if !ok || !two.Checked {
		t.Fatalf("option Two checked=%v (ok=%v), want true", two.Checked, ok)
	}
}

func TestSegmentedNilSelectionDoesNotPanic(t *testing.T) {
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Segmented(nil, periods, SegmentedProps{})
	}), 400, 120)
	tt.Advance(time.Second)
	if _, ok := tt.AccessByRole(ui.RoleRadio, "Week"); !ok {
		t.Fatalf("options not shown with no selection: %q", tt.Texts())
	}
	if err := tt.Click("Week"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if _, ok := tt.AccessByRole(ui.RoleRadio, "Week"); !ok {
		t.Fatalf("choosing with no selection lost the options: %q", tt.Texts())
	}
}
