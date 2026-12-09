package field

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func selectTester(t *testing.T, v *ui.Signal[string], p SelectProps) *ui.Tester {
	p.Options = []SelectOption{
		{Value: "gpt", Label: "GPT-5"},
		{Value: "claude", Label: "Claude"},
		{Value: "gemini", Label: "Gemini", Disabled: true},
	}
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			Select(v, p).Style(s.Width(240))
		})
	}, 400, 300)
}

func TestSelectShowsPlaceholderThenChoice(t *testing.T) {
	v := ui.NewSignal("")
	tt := selectTester(t, v, SelectProps{Placeholder: "Pick a model"})
	if !tt.HasText("Pick a model") {
		t.Fatalf("texts %q, want the placeholder", tt.Texts())
	}
	if err := tt.Click("Pick a model"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	if !tt.HasText("Claude") {
		t.Fatalf("popup not open: %q", tt.Texts())
	}
	tt.Click("Claude")
	tt.Advance(time.Second)
	tt.Frame()
	if v.Get() != "claude" {
		t.Fatalf("value %q after choosing Claude", v.Get())
	}
	if tt.HasText("GPT-5") || !tt.HasText("Claude") {
		t.Errorf("after choosing: %q, want the popup closed and Claude in the trigger", tt.Texts())
	}
}

func TestSelectPopupMatchesTriggerAndMarksChoice(t *testing.T) {
	tk := theme.Light()
	v := ui.NewSignal("gpt")
	tt := selectTester(t, v, SelectProps{})
	tt.Click("GPT-5")
	tt.Advance(time.Second)
	tt.Frame()
	claude, ok := tt.Find("Claude")
	if !ok {
		t.Fatal("popup not open")
	}
	if claude.X < 20 || claude.X > 40 {
		t.Errorf("option at x %v, want the popup under the trigger at 20", claude.X)
	}
	check := false
	row := claude.Y - 32 + claude.H/2
	for x := float32(200); x < 260; x++ {
		for dy := float32(-3); dy <= 3; dy++ {
			if testkit.Near(testkit.PixelAt(tt, 400, x, row+dy), tk.Primary) {
				check = true
			}
		}
	}
	if !check {
		t.Error("chosen option has no Primary check at the end of its row")
	}
	tt.Click("Gemini")
	tt.Advance(time.Second)
	if v.Get() != "gpt" {
		t.Errorf("disabled option chosen: %q", v.Get())
	}
}

func TestSelectOnChangeOnlyOnUserChoice(t *testing.T) {
	v := ui.NewSignal("gpt")
	var got []string
	tt := selectTester(t, v, SelectProps{OnChange: func(value string) { got = append(got, value) }})
	v.Set("claude")
	tt.Advance(time.Second)
	if len(got) != 0 {
		t.Fatalf("programmatic update ran OnChange: %v", got)
	}
	if !tt.HasText("Claude") {
		t.Errorf("programmatic update did not show: %q", tt.Texts())
	}
	tt.Click("Claude")
	tt.Advance(time.Second)
	tt.Click("GPT-5")
	tt.Advance(time.Second)
	tt.Frame()
	if !slices.Equal(got, []string{"gpt"}) {
		t.Errorf("OnChange %v after choosing GPT-5, want [gpt]", got)
	}
}

func TestSelectOptionsSourceAndDuplicateLabels(t *testing.T) {
	v := ui.NewSignal("a")
	opts := ui.NewSignalFunc([]SelectOption{
		{Value: "a", Label: "Same"},
		{Value: "b", Label: "Same"},
	}, slices.Equal)
	var got []string
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			Select(v, SelectProps{
				OptionsSource: opts.Get,
				OnChange:      func(value string) { got = append(got, value) },
			}).Style(s.Width(240))
		})
	}, 400, 300)

	// The second of two options with the same label is still its own value.
	tt.Click("Same")
	tt.Advance(time.Second)
	tt.Key(0, ui.KeyDown)
	tt.Key(0, ui.KeyEnter)
	tt.Advance(time.Second)
	tt.Frame()
	if v.Get() != "b" {
		t.Fatalf("keyboard chose %q, want b for the second Same", v.Get())
	}
	if !slices.Equal(got, []string{"b"}) {
		t.Errorf("OnChange %v, want [b]", got)
	}

	// The source's options follow their signal.
	opts.Set([]SelectOption{{Value: "b", Label: "Same"}, {Value: "c", Label: "Gamma"}})
	tt.Advance(time.Second)
	tt.Click("Same")
	tt.Advance(time.Second)
	if !tt.HasText("Gamma") {
		t.Fatalf("popup %q, want the new option", tt.Texts())
	}
	tt.Click("Gamma")
	tt.Advance(time.Second)
	tt.Frame()
	if v.Get() != "c" {
		t.Errorf("value %q after choosing Gamma", v.Get())
	}
}

func TestSelectPlaceholderTextAndDisabledWhen(t *testing.T) {
	v := ui.NewSignal("")
	placeholder := ui.NewSignal("first")
	disabled := ui.NewSignal(false)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			Select(v, SelectProps{
				Options:         []SelectOption{{Value: "a", Label: "Alpha"}},
				Placeholder:     "static",
				PlaceholderText: placeholder.Get,
				DisabledWhen:    disabled.Get,
			})
		})
	}, 400, 300)
	if !tt.HasText("first") {
		t.Fatalf("texts %q, want the first placeholder", tt.Texts())
	}
	placeholder.Set("second")
	tt.Advance(time.Second)
	if !tt.HasText("second") || tt.HasText("first") {
		t.Errorf("texts %q, want the second placeholder", tt.Texts())
	}
	disabled.Set(true)
	tt.Advance(time.Second)
	tt.Click("second")
	tt.Advance(time.Second)
	if tt.HasText("Alpha") {
		t.Error("a disabled select opened")
	}
}

func TestSelectPopupMatchesTriggerWidthAfterResize(t *testing.T) {
	v := ui.NewSignal("gpt")
	boxWidth := ui.NewSignal(float32(200))
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			ui.Column().Style(s.Width(boxWidth)).Children(func() {
				Select(v, SelectProps{
					Options: []SelectOption{
						{Value: "gpt", Label: "GPT-5"},
						{Value: "claude", Label: "Claude"},
					},
				}).Style(s.Width(s.Fill))
			})
		})
	}, 500, 300)

	// Open popup at initial 200 DIP width, then resize while open (200 -> 360 -> 120)
	// so the test exercises MatchWidth reactively on an open popup.
	if err := tt.Click("GPT-5"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	tt.Frame()

	assertPopupWidth := func(want float32) {
		t.Helper()
		popup, ok := tt.AccessByRole(ui.RoleList, "")
		if !ok {
			t.Fatalf("popup list not found at width %v", want)
		}
		if math.Abs(float64(popup.Bounds.W-want)) > 1 {
			t.Errorf("open popup width = %v, want %v", popup.Bounds.W, want)
		}
	}
	assertPopupWidth(200)

	boxWidth.Set(360)
	tt.Advance(time.Second)
	tt.Frame()
	assertPopupWidth(360)

	boxWidth.Set(120)
	tt.Advance(time.Second)
	tt.Frame()
	assertPopupWidth(120)
}

func TestSelectTooltipTruncated(t *testing.T) {
	longLabel := "Extremely long model name that definitely overflows a narrow select"
	shortLabel := "Short"
	v := ui.NewSignal("long")
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			Select(v, SelectProps{
				Options: []SelectOption{
					{Value: "long", Label: longLabel},
					{Value: "short", Label: shortLabel},
				},
			}).Style(s.Width(120))
		})
	}, 400, 300)

	// Truncated trigger text shows tooltip on hover.
	trRect, ok := tt.Find(longLabel)
	if !ok {
		t.Fatal("trigger text not found")
	}
	tt.MoveTo(trRect.Center())
	tt.Advance(time.Second)
	if n := strings.Count(strings.Join(tt.Texts(), "\n"), longLabel); n != 2 {
		t.Fatalf("truncated trigger text shown %d times on hover, want 2 (with tooltip): %q", n, tt.Texts())
	}
	tt.MoveTo(ui.Point{X: 390, Y: 290})
	tt.Advance(time.Second)

	// Open popup: hovering clipped option does NOT spawn a tooltip and a single
	// Escape immediately closes the Select popup.
	if err := tt.Click(longLabel); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	tt.Frame()

	// Find the option row for longLabel (below the trigger).
	shortRect, ok := tt.Find(shortLabel)
	if !ok {
		t.Fatal("short option not found in popup")
	}
	// Long option is directly above short option in the popup.
	tt.MoveTo(ui.Point{X: shortRect.X + 20, Y: shortRect.Y - 24})
	tt.Advance(time.Second)
	tt.Frame()
	// Trigger (1) + popup option (1) = 2 occurrences (no tooltip).
	if n := strings.Count(strings.Join(tt.Texts(), "\n"), longLabel); n != 2 {
		t.Fatalf("truncated option text shown %d times on hover, want 2 (trigger + option, no tooltip): %q", n, tt.Texts())
	}
	if _, ok := tt.AccessByRole(ui.RoleTooltip, ""); ok {
		t.Fatalf("unexpected tooltip on clipped select option; access=%+v", tt.AccessAll())
	}

	// A single Escape immediately closes the open Select popup.
	tt.Key(0, ui.KeyEscape)
	tt.Advance(time.Second)
	tt.Frame()
	if tt.HasText(shortLabel) {
		t.Fatalf("single Escape while hovering clipped option did not close Select popup: %q", tt.Texts())
	}

	// Re-open popup, choose short option, and verify trigger text does not show a tooltip when not truncated.
	if err := tt.Click(longLabel); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	tt.Frame()
	shortRect, ok = tt.Find(shortLabel)
	if !ok {
		t.Fatal("short option not found after re-opening popup")
	}
	tt.ClickAt(shortRect.Center())
	tt.Advance(time.Second)
	tt.Frame()
	shortTrigger, ok := tt.Find(shortLabel)
	if !ok {
		t.Fatal("short trigger text not found")
	}
	tt.MoveTo(shortTrigger.Center())
	tt.Advance(time.Second)
	if n := strings.Count(strings.Join(tt.Texts(), "\n"), shortLabel); n != 1 {
		t.Fatalf("non-truncated trigger text shown %d times on hover, want 1 (no tooltip): %q", n, tt.Texts())
	}
}
