package field

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func numberTester(t *testing.T, v *ui.Signal[float64], p InputNumberProps) *ui.Tester {
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			InputNumber(v, p).Label("count")
			ui.Button("Elsewhere")
		})
	}, 400, 200)
}

func clickRole(t *testing.T, tt *ui.Tester, role ui.AccessRole, name string) {
	t.Helper()
	info, ok := tt.AccessByRole(role, name)
	if !ok {
		t.Fatalf("no %v %q", role, name)
	}
	tt.ClickAt(info.Bounds.Center())
	tt.Frame()
}

func TestInputNumberTypesAndCommits(t *testing.T) {
	v := ui.NewSignal(3.0)
	tt := numberTester(t, v, InputNumberProps{Min: 0, Max: 10})
	tt.Click("count")
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("42")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if v.Get() != 10 {
		t.Errorf("value %v after typing 42 into 0–10, want it clamped to 10", v.Get())
	}
	tt.Key(0, ui.KeyDown)
	tt.Frame()
	if v.Get() != 9 {
		t.Errorf("value %v after Down, want 9", v.Get())
	}
}

func TestInputNumberControlsStep(t *testing.T) {
	v := ui.NewSignal(1.0)
	tt := numberTester(t, v, InputNumberProps{Step: 0.5, Precision: 2})
	clickRole(t, tt, ui.RoleButton, "Increase")
	clickRole(t, tt, ui.RoleButton, "Increase")
	if v.Get() != 2 {
		t.Fatalf("value %v after two increases by 0.5, want 2", v.Get())
	}
	clickRole(t, tt, ui.RoleButton, "Decrease")
	if v.Get() != 1.5 {
		t.Errorf("value %v after a decrease, want 1.5", v.Get())
	}
	if info, _ := tt.AccessByRole(ui.RoleTextField, "count"); info.Value != "1.50" {
		t.Errorf("field shows %q, want 1.50 at precision 2", info.Value)
	}
}

func TestInputNumberOnChangeOnlyOnUserEdits(t *testing.T) {
	v := ui.NewSignal(1.0)
	var got []float64
	tt := numberTester(t, v, InputNumberProps{Step: 1, OnChange: func(n float64) { got = append(got, n) }})

	clickRole(t, tt, ui.RoleButton, "Increase")
	if len(got) != 1 || got[0] != 2 {
		t.Fatalf("after a click: onChange %v, want [2]", got)
	}

	v.Set(7)
	tt.Advance(time.Second)
	if len(got) != 1 {
		t.Errorf("programmatic update notified OnChange: %v", got)
	}

	tt.Click("count")
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("3")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if len(got) != 2 || got[1] != 3 {
		t.Errorf("after typing: onChange %v, want [2 3]", got)
	}
	if v.Get() != 3 {
		t.Errorf("value %v after typing 3, want 3", v.Get())
	}
}

func TestInputPasswordHidesUntilShown(t *testing.T) {
	v := ui.NewSignal("hunter2")
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			InputPassword(v, InputProps{}).Label("password")
		})
	}, 400, 200)
	shown := func() string { info, _ := tt.AccessByRole(ui.RoleTextField, "password"); return info.Value }
	if shown() == "hunter2" {
		t.Fatal("password shows in plain text")
	}
	clickRole(t, tt, ui.RoleButton, "Show password")
	if got := shown(); got != "hunter2" {
		t.Errorf("field holds %q after Show password", got)
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "Hide password"); !ok {
		t.Error("toggle not renamed to Hide password")
	}
}

func TestInputNumberRightToLeftPutsTheStepperAtTheEnd(t *testing.T) {
	v := ui.NewSignal(1.0)
	tt := numberTester(t, v, InputNumberProps{})
	tt.SetDirection(ui.RightToLeft)
	tt.Advance(time.Second)
	field := role(t, tt, ui.RoleTextField, "count")
	inc := role(t, tt, ui.RoleButton, "Increase")
	dec := role(t, tt, ui.RoleButton, "Decrease")
	if inc.X+inc.W > field.X+1 {
		t.Errorf("Increase %v is not left of the field %v right to left", inc, field)
	}
	if dec.X+dec.W > field.X+1 {
		t.Errorf("Decrease %v is not left of the field %v right to left", dec, field)
	}
	tt.ClickAt(inc.Center())
	if v.Get() != 2 {
		t.Errorf("value %v after Increase right to left, want 2", v.Get())
	}
}

func TestInputNumberCmdEnterCommitsBeforeShortcut(t *testing.T) {
	v := ui.NewSignal(3.0)
	var events []string
	var observed []float64
	var changes []float64

	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			ui.Shortcut(ui.Cmd, ui.KeyEnter, func() {
				events = append(events, "shortcut")
				observed = append(observed, v.Get())
			})
			InputNumber(v, InputNumberProps{
				Min: 0,
				Max: 100,
				OnChange: func(n float64) {
					events = append(events, "change")
					changes = append(changes, n)
				},
			}).Label("count")
		})
	}, 400, 200)

	if err := tt.Click("count"); err != nil {
		t.Fatal(err)
	}
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("42")
	tt.Key(ui.Cmd, ui.KeyEnter)
	tt.Frame()

	if v.Get() != 42 {
		t.Fatalf("value = %v after Cmd+Enter, want 42", v.Get())
	}
	if len(changes) != 1 || changes[0] != 42 {
		t.Fatalf("OnChange calls = %v, want [42]", changes)
	}
	if len(observed) != 1 || observed[0] != 42 {
		t.Fatalf("shortcut observed = %v, want [42]", observed)
	}
	if len(events) != 2 || events[0] != "change" || events[1] != "shortcut" {
		t.Fatalf("event order = %v, want [change shortcut]", events)
	}
	if info, _ := tt.AccessByRole(ui.RoleTextField, "count"); info.Value != "42" {
		t.Errorf("field shows %q, want 42", info.Value)
	}
}

func TestInputNumberCmdEnterClampsAndRevertsDraft(t *testing.T) {
	v := ui.NewSignal(3.0)
	var observed []float64
	var changes []float64

	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			ui.Shortcut(ui.Cmd, ui.KeyEnter, func() {
				observed = append(observed, v.Get())
			})
			InputNumber(v, InputNumberProps{
				Min:       0,
				Max:       10,
				Precision: 1,
				OnChange: func(n float64) {
					changes = append(changes, n)
				},
			}).Label("count")
		})
	}, 400, 200)

	if err := tt.Click("count"); err != nil {
		t.Fatal(err)
	}
	// Out-of-range draft clamps to Max=10 and formats with Precision=1 before shortcut runs.
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("999")
	tt.Key(ui.Cmd, ui.KeyEnter)
	tt.Frame()

	if v.Get() != 10 {
		t.Fatalf("value = %v after out-of-range Cmd+Enter, want 10", v.Get())
	}
	if len(observed) != 1 || observed[0] != 10 {
		t.Fatalf("shortcut observed = %v, want [10]", observed)
	}
	if len(changes) != 1 || changes[0] != 10 {
		t.Fatalf("OnChange = %v, want [10]", changes)
	}
	if info, _ := tt.AccessByRole(ui.RoleTextField, "count"); info.Value != "10.0" {
		t.Errorf("field shows %q after clamp, want 10.0", info.Value)
	}

	// Invalid draft reverts cleanly to 10.0 without firing OnChange.
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("abc")
	tt.Key(ui.Cmd, ui.KeyEnter)
	tt.Frame()

	if v.Get() != 10 {
		t.Fatalf("value = %v after invalid Cmd+Enter, want 10", v.Get())
	}
	if len(observed) != 2 || observed[1] != 10 {
		t.Fatalf("shortcut observed = %v, want [10 10]", observed)
	}
	if len(changes) != 1 {
		t.Fatalf("invalid draft fired OnChange: %v", changes)
	}
	if info, _ := tt.AccessByRole(ui.RoleTextField, "count"); info.Value != "10.0" {
		t.Errorf("field shows %q after invalid revert, want 10.0", info.Value)
	}
}

func TestInputNumberDisabledAndReadOnlyDoNotMutate(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		v := ui.NewSignal(5.0)
		changes := 0
		shortcuts := 0
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			ui.Column().Style(s.Padding(20)).Children(func() {
				ui.Shortcut(ui.Cmd, ui.KeyEnter, func() { shortcuts++ })
				InputNumber(v, InputNumberProps{
					Min:      0,
					Max:      10,
					OnChange: func(float64) { changes++ },
				}).Label("count").Disabled(true)
			})
		}, 400, 200)

		info, ok := tt.AccessByRole(ui.RoleTextField, "count")
		if !ok {
			t.Fatal("no text field named count")
		}
		// Clicking outer chrome must not focus a disabled InputNumber.
		tt.ClickAt(ui.Point{X: info.Bounds.X - 6, Y: info.Bounds.Y + info.Bounds.H/2})
		tt.Frame()
		if tt.Focused("count") {
			t.Fatal("clicking outer chrome focused a disabled InputNumber")
		}

		clickRole(t, tt, ui.RoleButton, "Increase")
		clickRole(t, tt, ui.RoleButton, "Decrease")
		tt.Type("9")
		tt.Key(0, ui.KeyUp)
		tt.Key(0, ui.KeyEnter)
		tt.Key(ui.Cmd, ui.KeyEnter)
		tt.Frame()

		if v.Get() != 5 || changes != 0 {
			t.Fatalf("disabled InputNumber mutated value=%v changes=%d, want 5 / 0", v.Get(), changes)
		}
		if shortcuts != 1 {
			t.Errorf("enclosing Cmd+Enter shortcut ran %d times, want 1", shortcuts)
		}
	})

	t.Run("readonly", func(t *testing.T) {
		v := ui.NewSignal(5.0)
		changes := 0
		var observed []float64
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			ui.Column().Style(s.Padding(20)).Children(func() {
				ui.Shortcut(ui.Cmd, ui.KeyEnter, func() { observed = append(observed, v.Get()) })
				InputNumber(v, InputNumberProps{
					Min:      0,
					Max:      10,
					ReadOnly: true,
					OnChange: func(float64) { changes++ },
				}).Label("count")
			})
		}, 400, 200)

		if err := tt.Click("count"); err != nil {
			t.Fatal(err)
		}
		tt.Frame()
		if !tt.Focused("count") {
			t.Fatal("read-only InputNumber should remain focusable")
		}
		tt.Key(ui.Cmd, ui.KeyA)
		tt.Type("9")
		tt.Key(0, ui.KeyUp)
		tt.Key(0, ui.KeyDown)
		tt.Key(0, ui.KeyEnter)
		tt.Key(ui.Cmd, ui.KeyEnter)
		tt.Frame()
		clickRole(t, tt, ui.RoleButton, "Increase")
		clickRole(t, tt, ui.RoleButton, "Decrease")

		if v.Get() != 5 || changes != 0 {
			t.Fatalf("read-only InputNumber mutated value=%v changes=%d, want 5 / 0", v.Get(), changes)
		}
		if len(observed) != 1 || observed[0] != 5 {
			t.Fatalf("enclosing Cmd+Enter shortcut observed %v, want [5]", observed)
		}
	})
}

func TestInputNumberOuterChromeFocusesInput(t *testing.T) {
	v := ui.NewSignal(1.0)
	tt := numberTester(t, v, InputNumberProps{})
	info, ok := tt.AccessByRole(ui.RoleTextField, "count")
	if !ok {
		t.Fatal("no text field named count")
	}
	// Click the left padding of the outer fieldRow chrome.
	tt.ClickAt(ui.Point{X: info.Bounds.X - 6, Y: info.Bounds.Y + info.Bounds.H/2})
	tt.Frame()
	if !tt.Focused("count") {
		t.Fatal("clicking InputNumber outer chrome did not focus the text input")
	}
}

func TestInputNumberComposingCmdEnterDoesNotCommitOrTriggerShortcut(t *testing.T) {
	v := ui.NewSignal(5.0)
	changes := 0
	shortcuts := 0
	var elsewhere ui.Element

	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			ui.Shortcut(ui.Cmd, ui.KeyEnter, func() {
				shortcuts++
				elsewhere.Focus()
			})
			InputNumber(v, InputNumberProps{
				Min:      0,
				Max:      10,
				OnChange: func(float64) { changes++ },
			}).Label("count")
			elsewhere = ui.Button("Elsewhere")
		})
	}, 400, 200)

	if err := tt.Click("count"); err != nil {
		t.Fatal(err)
	}
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("9")
	tt.Compose("a", 1)
	tt.Key(0, ui.KeyUp)
	tt.Key(0, ui.KeyDown)
	tt.Key(ui.Cmd, ui.KeyEnter)
	tt.Frame()

	if v.Get() != 5 || changes != 0 {
		t.Fatalf("composing Cmd+Enter mutated value=%v changes=%d, want 5 / 0", v.Get(), changes)
	}
	if shortcuts != 0 {
		t.Fatalf("enclosing Cmd+Enter shortcut ran %d times during IME composition, want 0", shortcuts)
	}
	if !tt.Focused("count") {
		t.Fatal("focus left InputNumber during IME composition Cmd+Enter")
	}
}

func TestInputNumberDynamicDisableDoesNotCommitPendingDraft(t *testing.T) {
	v := ui.NewSignal(5.0)
	disabled := ui.NewSignal(false)
	changes := 0
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			InputNumber(v, InputNumberProps{
				Min:          0,
				Max:          10,
				DisabledWhen: disabled.Get,
				OnChange:     func(float64) { changes++ },
			}).Label("count")
			ui.Button("Elsewhere")
		})
	}, 400, 200)

	if err := tt.Click("count"); err != nil {
		t.Fatal(err)
	}
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("9")

	// Disabling via DisabledWhen while focused must not commit the pending draft "9".
	disabled.Set(true)
	if v.Get() != 5 || changes != 0 {
		t.Fatalf("immediately on disable: value=%v changes=%d, want 5 / 0", v.Get(), changes)
	}
	tt.Frame()
	if v.Get() != 5 || changes != 0 {
		t.Fatalf("after frame on disable: value=%v changes=%d, want 5 / 0", v.Get(), changes)
	}
	if tt.Focused("count") {
		t.Fatal("disabled InputNumber kept focus")
	}

	// Re-enabling must not spuriously commit the old draft either.
	disabled.Set(false)
	tt.Frame()
	if v.Get() != 5 || changes != 0 {
		t.Fatalf("after re-enable: value=%v changes=%d, want 5 / 0", v.Get(), changes)
	}

	// Normal blur (clicking Elsewhere) after editing must commit synchronously.
	if err := tt.Click("count"); err != nil {
		t.Fatal(err)
	}
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("8")
	if err := tt.Click("Elsewhere"); err != nil {
		t.Fatal(err)
	}
	if v.Get() != 8 || changes != 1 {
		t.Fatalf("normal blur commit: value=%v changes=%d, want 8 / 1", v.Get(), changes)
	}
}

func TestInputNumberBlurCommitsSynchronouslyForSaveHiddenAndOffscreen(t *testing.T) {
	t.Run("save_button_and_next_field_focus", func(t *testing.T) {
		v := ui.NewSignal(5.0)
		var savedVal float64
		var nextFocusVal float64
		var events []string
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			ui.Column().Style(s.Padding(20), s.Gap(8)).Children(func() {
				InputNumber(v, InputNumberProps{
					Min: 0,
					Max: 20,
					OnChange: func(n float64) {
						events = append(events, "change")
					},
				}).Label("count")
				ui.Button("Save").OnClick(func() {
					events = append(events, "save")
					savedVal = v.Peek()
				})
				ui.TextInput(ui.NewSignal("")).Label("next").OnFocus(func(has bool) {
					if has {
						nextFocusVal = v.Peek()
					}
				})
			})
		}, 400, 240)

		if err := tt.Click("count"); err != nil {
			t.Fatal(err)
		}
		tt.Key(ui.Cmd, ui.KeyA)
		tt.Type("9")
		if err := tt.Click("Save"); err != nil {
			t.Fatal(err)
		}
		if savedVal != 9 || v.Get() != 9 {
			t.Fatalf("Save observed %v (signal %v), want 9", savedVal, v.Get())
		}
		if len(events) != 2 || events[0] != "change" || events[1] != "save" {
			t.Fatalf("event order = %v, want [change save]", events)
		}

		// Focusing the next field must also observe the synchronously committed draft.
		if err := tt.Click("count"); err != nil {
			t.Fatal(err)
		}
		tt.Key(ui.Cmd, ui.KeyA)
		tt.Type("12")
		if err := tt.Click("next"); err != nil {
			t.Fatal(err)
		}
		if nextFocusVal != 12 || v.Get() != 12 {
			t.Fatalf("next field OnFocus observed %v (signal %v), want 12", nextFocusVal, v.Get())
		}
	})

	t.Run("hidden_field_commits_on_blur", func(t *testing.T) {
		v := ui.NewSignal(5.0)
		hidden := ui.NewSignal(false)
		changes := 0
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			ui.Column().Style(s.Padding(20)).Children(func() {
				InputNumber(v, InputNumberProps{
					Min:      0,
					Max:      20,
					OnChange: func(float64) { changes++ },
				}).Label("count").Hidden(hidden)
			})
		}, 400, 200)

		if err := tt.Click("count"); err != nil {
			t.Fatal(err)
		}
		tt.Key(ui.Cmd, ui.KeyA)
		tt.Type("9")
		hidden.Set(true)
		tt.Advance(time.Second)
		if v.Get() != 9 || changes != 1 {
			t.Fatalf("hiding focused InputNumber: value=%v changes=%d, want 9 / 1", v.Get(), changes)
		}
	})
}
