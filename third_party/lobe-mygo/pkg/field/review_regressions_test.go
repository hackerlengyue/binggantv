package field

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func TestCalendarAndDatePickerProgrammaticUpdatesAndToday(t *testing.T) {
	start := time.Date(2026, 11, 8, 23, 59, 0, 0, time.Local)
	val := ui.NewSignal(time.Date(2026, 11, 8, 0, 0, 0, 0, time.Local))
	tt := testkit.NewTesterWith(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(12), s.Gap(8)).Children(func() {
			Calendar(val, CalendarProps{})
			DatePicker(val, DatePickerProps{AllowClear: true})
		})
	}, 420, 520, ui.TesterOptions{Now: start})

	// Programmatic update to another month outside any handler must not panic.
	val.Set(time.Date(2026, 12, 8, 0, 0, 0, 0, time.Local))
	tt.Frame()
	if info, ok := tt.AccessByRole(ui.RoleButton, "2026-12-08"); !ok || !info.Checked {
		t.Fatalf("2026-12-08 checked=%v ok=%v, want true", info.Checked, ok)
	}

	// Same-month programmatic update updates accessibility Checked state.
	val.Set(time.Date(2026, 12, 15, 0, 0, 0, 0, time.Local))
	tt.Frame()
	if info, ok := tt.AccessByRole(ui.RoleButton, "2026-12-08"); !ok || info.Checked {
		t.Fatalf("2026-12-08 remained checked=%v ok=%v", info.Checked, ok)
	}
	if info, ok := tt.AccessByRole(ui.RoleButton, "2026-12-15"); !ok || !info.Checked {
		t.Fatalf("2026-12-15 checked=%v ok=%v, want true", info.Checked, ok)
	}

	// Programmatic clear on DatePicker must not panic.
	val.Set(time.Time{})
	tt.Frame()

	// Crossing midnight updates what Today selects.
	tt.Advance(2 * time.Minute)
	clickRole(t, tt, ui.RoleButton, "Today")
	wantToday := time.Date(2026, 11, 9, 0, 0, 0, 0, time.Local)
	if !sameDay(val.Peek(), wantToday) {
		t.Fatalf("Today after midnight selected %v, want %v", val.Peek(), wantToday)
	}
}

func TestInputNumberFocusProgrammaticStepAndNaN(t *testing.T) {
	v := ui.NewSignal(1.0)
	var got []float64
	tt := numberTester(t, v, InputNumberProps{Step: 1, OnChange: func(n float64) { got = append(got, n) }})

	// Focus showing 1, programmatically set 7, blur without typing: keeps 7 and emits no OnChange.
	tt.Click("count")
	v.Set(7)
	tt.Frame()
	tt.Click("Elsewhere")
	tt.Frame()
	if v.Peek() != 7 || len(got) != 0 {
		t.Fatalf("after focus+programmatic+blur: v=%v got=%v, want 7 and []", v.Peek(), got)
	}

	// Typing 5 then clicking Increase emits only [6], not [5, 6].
	tt.Click("count")
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("5")
	clickRole(t, tt, ui.RoleButton, "Increase")
	if v.Peek() != 6 || len(got) != 1 || got[0] != 6 {
		t.Fatalf("after typing 5 + Increase: v=%v got=%v, want 6 and [6]", v.Peek(), got)
	}

	// Submitting NaN and blurring reverts to 6 without firing OnChange.
	tt.Click("count")
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("NaN")
	tt.Key(0, ui.KeyEnter)
	tt.Click("Elsewhere")
	tt.Frame()
	if v.Peek() != 6 || len(got) != 1 {
		t.Fatalf("after NaN submit+blur: v=%v got=%v, want 6 and [6]", v.Peek(), got)
	}
}

func TestSelectKeyboardHandlesOptionsSourceReorderAndRemoval(t *testing.T) {
	sel := ui.NewSignal("b")
	opts := ui.NewSignalFunc([]SelectOption{
		{Value: "a", Label: "A"},
		{Value: "b", Label: "B"},
		{Value: "c", Label: "C"},
	}, func(_, _ []SelectOption) bool { return false })
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20), s.Width(240)).Children(func() {
			Select(sel, SelectProps{OptionsSource: opts.Get})
		})
	}, 400, 300)

	// Open with B selected, reorder to C, B, A, press Down then Enter -> selects A.
	tt.Key(0, ui.KeyTab)
	tt.Key(0, ui.KeyEnter)
	tt.Advance(time.Second)
	opts.Set([]SelectOption{
		{Value: "c", Label: "C"},
		{Value: "b", Label: "B"},
		{Value: "a", Label: "A"},
	})
	tt.Frame()
	tt.Key(0, ui.KeyDown)
	tt.Key(0, ui.KeyEnter)
	tt.Advance(time.Second)
	if sel.Peek() != "a" {
		t.Fatalf("after reorder + Down + Enter: selected=%q, want %q", sel.Peek(), "a")
	}

	// Open with A selected, remove A while open, press End then Enter -> selects B.
	tt.Key(0, ui.KeyEnter)
	tt.Advance(time.Second)
	opts.Set([]SelectOption{
		{Value: "c", Label: "C"},
		{Value: "b", Label: "B"},
	})
	tt.Frame()
	tt.Key(0, ui.KeyEnd)
	tt.Key(0, ui.KeyEnter)
	tt.Advance(time.Second)
	if sel.Peek() != "b" {
		t.Fatalf("after focused removal + End + Enter: selected=%q, want %q", sel.Peek(), "b")
	}
}

func TestSearchBarKeepsOnSearchWhenCallerChainsOnSubmit(t *testing.T) {
	q := ui.NewSignal("hello")
	searched, submitted := "", 0
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20), s.Width(240)).Children(func() {
			sb := SearchBar(q, SearchBarProps{
				OnSearch: func(s string) { searched = s },
			})
			sb.OnSubmit(func() { submitted++ })
			sb.Label("search")
		})
	}, 400, 200)
	tt.Click("search")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if searched != "hello" || submitted != 1 {
		t.Fatalf("searched=%q submitted=%d, want %q and 1", searched, submitted, "hello")
	}
}

func TestOTPAndUploadAvoidStaleCallbacks(t *testing.T) {
	// OTP: re-normalizing "a1234" back to "1234" must not fire OnComplete again.
	code := ui.NewSignal("1234")
	completes := 0
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			InputOTP(code, InputOTPProps{Length: 4, OnComplete: func(string) { completes++ }})
		})
	}, 400, 200)
	code.Set("a1234")
	tt.Frame()
	if code.Peek() != "1234" || completes != 0 {
		t.Fatalf("OTP re-normalize: code=%q completes=%d, want 1234 and 0", code.Peek(), completes)
	}

	// Upload: releasing picker after Upload unmounts must not call OnFiles.
	show := ui.NewSignal(true)
	gate := make(chan struct{})
	delivered := 0
	tt2 := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Show(show.Get, func() {
			Upload(UploadProps{
				Picker: func(PickOptions) ([]File, error) {
					<-gate
					return []File{{Name: "a.txt"}}, nil
				},
				OnFiles: func([]File) { delivered++ },
			}, func() { ui.Text("Pick") })
		})
	}, 400, 200)
	tt2.Click("Pick")
	show.Set(false)
	tt2.Frame()
	close(gate)
	time.Sleep(20 * time.Millisecond)
	tt2.Frame()
	if delivered != 0 {
		t.Fatalf("Upload delivered %d callbacks after unmount, want 0", delivered)
	}
}
