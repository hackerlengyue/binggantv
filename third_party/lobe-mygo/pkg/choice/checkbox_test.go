package choice

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func checkboxBox(t *testing.T, tt *ui.Tester, name string) ui.Rect {
	t.Helper()
	info, ok := tt.AccessByRole(ui.RoleCheckBox, name)
	if !ok {
		t.Fatalf("no checkbox named %q; texts %q", name, tt.Texts())
	}
	return info.Bounds
}

func TestCheckboxTogglesAndFills(t *testing.T) {
	tk := theme.Light()
	checked := ui.NewSignal(false)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Checkbox(checked, "Agree", CheckboxProps{})
	}), 200, 100)
	label, ok := tt.Find("Agree")
	if !ok {
		t.Fatal("label not shown")
	}
	b := checkboxBox(t, tt, "Agree")
	glyph := ui.Rect{X: b.X, Y: b.Y + (b.H-16)/2, W: 16, H: 16}
	if gap := label.X - (glyph.X + 16); gap != 8 {
		t.Errorf("label starts %v DIPs after the box, want 8", gap)
	}
	if got := testkit.PixelAt(tt, 200, glyph.X+3, glyph.Y+3); !testkit.Near(got, tk.BgContainer) {
		t.Errorf("unchecked fill = %+v, want BgContainer", got)
	}
	if err := tt.Click("Agree"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	tt.Frame()
	if !checked.Get() {
		t.Fatal("clicking the label did not check the box")
	}
	if got := testkit.PixelAt(tt, 200, glyph.X+2, glyph.Y+2); !testkit.Near(got, tk.Primary) {
		t.Errorf("checked fill = %+v, want Primary %+v", got, tk.Primary)
	}
}

func TestCheckboxIndeterminateFills(t *testing.T) {
	tk := theme.Light()
	checked := ui.NewSignal(false)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Checkbox(checked, "Agree", CheckboxProps{Indeterminate: true})
	}), 200, 100)
	b := checkboxBox(t, tt, "Agree")
	glyph := ui.Rect{X: b.X, Y: b.Y + (b.H-16)/2, W: 16, H: 16}
	if got := testkit.PixelAt(tt, 200, glyph.X+2, glyph.Y+2); !testkit.Near(got, tk.Primary) {
		t.Errorf("indeterminate fill = %+v, want Primary", got)
	}
	if info, _ := tt.AccessByRole(ui.RoleCheckBox, "Agree"); !info.Mixed {
		t.Error("indeterminate checkbox does not report mixed to assistive technology")
	}
}

func TestCheckboxDynamicLabelAndOnChange(t *testing.T) {
	checked := ui.NewSignal(false)
	label := ui.NewSignal("Agree")
	changes := 0
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Checkbox(checked, label.Get, CheckboxProps{}).OnChange(func() { changes++ })
	}), 200, 100)
	tt.Frame()
	if !tt.HasText("Agree") {
		t.Fatalf("texts %q, want the label", tt.Texts())
	}
	label.Set("I agree")
	tt.Frame()
	if !tt.HasText("I agree") || tt.HasText("Agree") {
		t.Fatalf("texts %q after renaming, want the new label only", tt.Texts())
	}
	checkboxBox(t, tt, "I agree")

	// The app's own writes do not run OnChange.
	checked.Set(true)
	tt.Frame()
	if changes != 0 {
		t.Errorf("programmatic Set ran OnChange %d times", changes)
	}

	// The user's click does, and turns the box off again.
	if err := tt.Click("I agree"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	tt.Frame()
	if changes != 1 {
		t.Errorf("click ran OnChange %d times, want 1", changes)
	}
	if checked.Get() {
		t.Error("click did not uncheck the box")
	}
}

func TestCheckboxFocusRingOnBoxNotRow(t *testing.T) {
	tk := theme.Light()
	checked := ui.NewSignal(false)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			Checkbox(checked, "Agree", CheckboxProps{}).Style(s.Width(300))
		})
	}, 360, 100)
	tt.Key(0, ui.KeyTab)
	tt.Frame()

	b := checkboxBox(t, tt, "Agree")
	glyph := ui.Rect{X: b.X, Y: b.Y + (b.H-16)/2, W: 16, H: 16}

	// Focus ring should appear around the 16x16 box (just outside its top edge).
	foundRing := false
	for dy := float32(1); dy <= 5; dy++ {
		got := testkit.PixelAt(tt, 360, glyph.X+8, glyph.Y-dy)
		if !testkit.Near(got, tk.BgLayout) {
			foundRing = true
			break
		}
	}
	if !foundRing {
		t.Errorf("no focus ring pixels found above the 16x16 checkbox box at %+v", glyph)
	}

	// No focus ring should appear at the far right of the 300-DIP row.
	for dy := float32(-4); dy <= 4; dy++ {
		if got := testkit.PixelAt(tt, 360, b.X+290, b.Y+dy); !testkit.Near(got, tk.BgLayout) {
			t.Errorf("unexpected focus ring pixel at far right of row (x=%v, y=%v): %+v, want BgLayout %+v", b.X+290, b.Y+dy, got, tk.BgLayout)
		}
	}
}

func TestCheckboxReactiveIndeterminate(t *testing.T) {
	tk := theme.Light()
	checked := ui.NewSignal(false)
	mixed := ui.NewSignal(false)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Checkbox(checked, "All", CheckboxProps{IndeterminateWhen: mixed.Get})
	}), 200, 100)

	if info, _ := tt.AccessByRole(ui.RoleCheckBox, "All"); info.Mixed {
		t.Fatal("initially should not be mixed")
	}
	mixed.Set(true)
	tt.Advance(time.Second)
	tt.Frame()
	if info, _ := tt.AccessByRole(ui.RoleCheckBox, "All"); !info.Mixed {
		t.Fatal("expected mixed after signal set to true")
	}
	b := checkboxBox(t, tt, "All")
	glyph := ui.Rect{X: b.X, Y: b.Y + (b.H-16)/2, W: 16, H: 16}
	if got := testkit.PixelAt(tt, 200, glyph.X+2, glyph.Y+2); !testkit.Near(got, tk.Primary) {
		t.Errorf("reactive mixed fill = %+v, want Primary %+v", got, tk.Primary)
	}

	// Clicking while mixed sets checked to true.
	if err := tt.Click("All"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !checked.Get() {
		t.Fatal("clicking mixed checkbox did not set checked=true")
	}

	// Transition back to non-mixed and click again to uncheck.
	mixed.Set(false)
	tt.Frame()
	if info, _ := tt.AccessByRole(ui.RoleCheckBox, "All"); info.Mixed {
		t.Fatal("expected non-mixed after signal set to false")
	}
	if err := tt.Click("All"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if checked.Get() {
		t.Fatal("clicking non-mixed checked checkbox did not uncheck")
	}
}

func TestCheckboxDisabledCursor(t *testing.T) {
	checked := ui.NewSignal(false)
	disabled := ui.NewSignal(false)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Checkbox(checked, "Agree", CheckboxProps{}).Disabled(disabled)
	}), 200, 100)
	b := checkboxBox(t, tt, "Agree")
	pt := ui.Point{X: b.X + 8, Y: b.Y + b.H/2}
	tt.MoveTo(pt)
	tt.Frame()
	if got := tt.Cursor(); got != s.CursorPointer {
		t.Fatalf("enabled cursor = %v, want CursorPointer", got)
	}
	disabled.Set(true)
	tt.Frame()
	tt.MoveTo(ui.Point{})
	tt.Frame()
	tt.MoveTo(pt)
	tt.Frame()
	if got := tt.Cursor(); got != s.CursorNotAllowed {
		t.Errorf("disabled cursor = %v, want CursorNotAllowed", got)
	}
}
