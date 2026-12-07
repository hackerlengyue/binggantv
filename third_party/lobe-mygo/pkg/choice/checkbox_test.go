package choice

import (
	"testing"
	"time"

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
