package field

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func hotkeyInputTester(t *testing.T, v *ui.Signal[string], p HotkeyInputProps) *ui.Tester {
	p.Platform = display.HotkeyOther
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20), s.Width(320)).Children(func() {
			HotkeyInput(v, p).Label("shortcut")
			ui.Button("Elsewhere")
		})
	}, 400, 200)
}

func TestHotkeyInputRecords(t *testing.T) {
	v := ui.NewSignal("")
	tt := hotkeyInputTester(t, v, HotkeyInputProps{})
	if !tt.HasText("Press keys to record shortcut") {
		t.Fatalf("texts %q, want the placeholder", tt.Texts())
	}
	tt.Click("shortcut")
	tt.Key(ui.Ctrl|ui.Shift, ui.KeyP)
	tt.Frame()
	if v.Get() != "mod+shift+p" {
		t.Fatalf("value %q after Ctrl+Shift+P, want mod+shift+p", v.Get())
	}
	if !tt.HasText("Shift") || !tt.HasText("P") {
		t.Errorf("texts %q, want the keys as caps", tt.Texts())
	}
}

func TestHotkeyInputRejectsInvalidAndConflicts(t *testing.T) {
	v := ui.NewSignal("mod+k")
	var conflicted []string
	tt := hotkeyInputTester(t, v, HotkeyInputProps{Conflicts: []string{"mod+s"}, OnConflict: func(k string) { conflicted = append(conflicted, k) }})
	tt.Click("shortcut")
	tt.Key(0, ui.KeyJ)
	tt.Frame()
	if v.Get() != "mod+k" || !tt.HasText("Shortcut must include a modifier key (Ctrl, Alt, Shift) and only one regular key.") {
		t.Errorf("J alone: value %q, texts %q", v.Get(), tt.Texts())
	}
	tt.Key(ui.Ctrl, ui.KeyS)
	tt.Frame()
	if v.Get() != "mod+k" || len(conflicted) != 1 || !tt.HasText("This shortcut conflicts with an existing one.") {
		t.Errorf("Ctrl+S: value %q conflicted %q texts %q", v.Get(), conflicted, tt.Texts())
	}
}

func TestHotkeyInputResetAndClear(t *testing.T) {
	v := ui.NewSignal("mod+j")
	tt := hotkeyInputTester(t, v, HotkeyInputProps{ResetValue: "mod+k", AllowClear: true})
	clickRole(t, tt, ui.RoleButton, "Reset to default")
	if v.Get() != "mod+k" {
		t.Fatalf("value %q after reset", v.Get())
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "Reset to default"); ok {
		t.Error("reset shows while the value is the default")
	}
	clickRole(t, tt, ui.RoleButton, "Clear binding")
	if v.Get() != "" {
		t.Errorf("value %q after clear", v.Get())
	}
}

func TestHotkeyInputAlignsToTheStart(t *testing.T) {
	v := ui.NewSignal("")
	tt := hotkeyInputTester(t, v, HotkeyInputProps{})
	if r, _ := tt.Find("Press keys to record shortcut"); r.X > 20+12+1 {
		t.Errorf("placeholder at x %v, want it at the start, after the 12 DIP padding", r.X)
	}
}

func TestHotkeyInputPlaceholderTextAndDisabledWhen(t *testing.T) {
	v := ui.NewSignal("")
	placeholder := ui.NewSignal("first")
	disabled := ui.NewSignal(false)
	var conflicted int
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20), s.Width(320)).Children(func() {
			HotkeyInput(v, HotkeyInputProps{
				Placeholder:     "static",
				PlaceholderText: placeholder.Get,
				DisabledWhen:    disabled.Get,
				OnConflict:      func(string) { conflicted++ },
			}).Label("shortcut")
		})
	}, 400, 200)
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
	info, ok := tt.AccessByRole(ui.RoleTextField, "shortcut")
	if !ok || !info.Disabled {
		t.Errorf("field disabled = %v, want true", info.Disabled)
	}
	tt.Click("second")
	tt.Key(ui.Ctrl, ui.KeyS)
	tt.Advance(time.Second)
	if v.Get() != "" || conflicted != 0 {
		t.Errorf("a disabled field recorded %q (conflicts %d)", v.Get(), conflicted)
	}
}
