package action

import (
	"strings"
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

func TestSegmentedBlockShrinksBesideSiblingAndFillsColumn(t *testing.T) {
	cases := []struct {
		name  string
		items []string
	}{
		{"two", []string{"First option", "Second option"}},
		{"three", []string{"Alpha option", "Beta option", "Gamma option"}},
		{"five", []string{"One item", "Two item", "Three item", "Four item", "Five item"}},
	}
	for _, tc := range cases {
		t.Run("row_beside_sibling_"+tc.name, func(t *testing.T) {
			sel := ui.NewSignal(0)
			var group ui.Element
			tt := testkit.NewTester(t, func() {
				theme.Apply()
				ui.Row().Style(s.Width(140), s.Gap(8), s.Align(s.Center)).Children(func() {
					ui.Box().Style(s.Width(44), s.Height(32), s.NoShrink(true))
					group = Segmented(sel, tc.items, SegmentedProps{Block: true})
				})
			}, 400, 120)
			tt.Advance(time.Second)
			tt.Frame()
			gb := group.Bounds()
			if gb.X+gb.W > 140.5 {
				t.Fatalf("block segmented right edge = %.2f (bounds=%+v), want <= 140", gb.X+gb.W, gb)
			}
			if gb.W <= 0 || gb.W > 88.5 {
				t.Fatalf("block segmented width beside 44-DIP sibling + 8-DIP gap = %.2f, want in (0, 88]", gb.W)
			}
			last := segment(t, tt, tc.items[len(tc.items)-1])
			if last.X+last.W > 140.5 {
				t.Fatalf("last segment right edge = %.2f, want <= 140", last.X+last.W)
			}
		})
	}

	t.Run("column_fills_full_width", func(t *testing.T) {
		sel := ui.NewSignal(0)
		var group ui.Element
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			ui.Column().Style(s.Width(260), s.Height(200), s.Align(s.Center)).Children(func() {
				group = Segmented(sel, periods, SegmentedProps{Block: true})
			})
		}, 400, 240)
		tt.Advance(time.Second)
		tt.Frame()
		gb := group.Bounds()
		if gb.W < 259 || gb.W > 261 {
			t.Fatalf("block segmented width in 260-DIP column = %.2f, want 260", gb.W)
		}
		if gb.H < 36 || gb.H > 44 {
			t.Fatalf("block segmented height in 200-DIP column = %.2f, want natural ~40", gb.H)
		}
	})

	t.Run("unconstrained_non_block_no_spurious_tooltip", func(t *testing.T) {
		sel := ui.NewSignal(0)
		tt := testkit.NewTester(t, testkit.Centered(func() {
			Segmented(sel, periods, SegmentedProps{})
		}), 400, 120)
		tt.Advance(time.Second)
		week := segment(t, tt, "Week")
		tt.MoveTo(week.Center())
		tt.Advance(time.Second)
		tt.Frame()
		if n := strings.Count(strings.Join(tt.Texts(), "\n"), "Week"); n != 1 {
			t.Errorf("unconstrained non-block Week text count = %d, want 1 (no spurious tooltip): %q", n, tt.Texts())
		}
	})
}

func TestSegmentedBlockFiveItemsIn140RowPaintsLabelsAndTooltip(t *testing.T) {
	tk := theme.Light()
	sel := ui.NewSignal(0)
	items := []string{"Alpha Option", "Beta Option", "Gamma Option", "Delta Option", "Epsilon Option"}
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Row().Style(s.Width(140)).Children(func() {
			Segmented(sel, items, SegmentedProps{Block: true})
		})
	}, 400, 120)
	tt.Advance(time.Second)
	tt.Frame()

	for i, label := range items {
		segBounds := segment(t, tt, label)
		if segBounds.X+segBounds.W > 140.5 {
			t.Fatalf("segment %d (%q) overflows 140-DIP row: %+v", i, label, segBounds)
		}
		lblRect, ok := tt.Find(label)
		if !ok {
			t.Fatalf("segment %d (%q) text node missing", i, label)
		}
		if lblRect.W <= 0 {
			t.Fatalf("segment %d (%q) label rect has zero width: %+v (seg=%+v)", i, label, lblRect, segBounds)
		}
		bg := tk.BgLayout
		if i == 0 {
			bg = tk.BgElevated
		}
		if ink := testkit.Ink(tt, 400, lblRect, bg); testkit.Near(ink, bg) {
			t.Errorf("segment %d (%q) painted no visible glyph/ellipsis pixels in %+v (ink=%+v bg=%+v)", i, label, lblRect, ink, bg)
		}
		tt.MoveTo(segBounds.Center())
		tt.Advance(time.Second)
		tt.Frame()
		if n := strings.Count(strings.Join(tt.Texts(), "\n"), label); n != 2 {
			t.Errorf("segment %d (%q) hover text count = %d, want 2 (label + truncation tooltip): %q", i, label, n, tt.Texts())
		}
		tt.MoveTo(ui.Point{X: 390, Y: 110})
		tt.Advance(time.Second)
		tt.Frame()
	}
}
