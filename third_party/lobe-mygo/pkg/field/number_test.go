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
