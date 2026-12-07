package field

import (
	"testing"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func editableTester(t *testing.T, v *ui.Signal[string], editing *ui.Signal[bool], p EditableTextProps) *ui.Tester {
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20), s.Width(360)).Children(func() { EditableText(v, editing, p) })
	}, 400, 200)
}

func TestEditableTextEditsAndSaves(t *testing.T) {
	v := ui.NewSignal("Lobe")
	editing := ui.NewSignal(false)
	var ended []string
	tt := editableTester(t, v, editing, EditableTextProps{OnChangeEnd: func(s string) { ended = append(ended, s) }})
	if !tt.HasText("Lobe") {
		t.Fatalf("texts %q", tt.Texts())
	}
	clickRole(t, tt, ui.RoleButton, "Edit")
	if !editing.Get() {
		t.Fatal("Edit did not start editing")
	}
	tt.Type(" UI")
	tt.Frame()
	if v.Get() != "Lobe" {
		t.Errorf("value %q changed before saving", v.Get())
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "Reset"); !ok {
		t.Error("no Reset button with a changed draft")
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if v.Get() != "Lobe UI" || editing.Get() || len(ended) != 1 {
		t.Errorf("after Enter: value %q editing %v ended %q", v.Get(), editing.Get(), ended)
	}
}

func TestEditableTextEscapeCancels(t *testing.T) {
	v := ui.NewSignal("Lobe")
	editing := ui.NewSignal(false)
	tt := editableTester(t, v, editing, EditableTextProps{})
	clickRole(t, tt, ui.RoleButton, "Edit")
	tt.Type("!!")
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if v.Get() != "Lobe" || editing.Get() {
		t.Errorf("after Escape: value %q editing %v", v.Get(), editing.Get())
	}
	editing.Set(true)
	tt.Frame()
	if info, ok := tt.AccessByRole(ui.RoleTextField, ""); !ok || info.Value != "Lobe" {
		t.Errorf("editing started from outside shows %q, want the value, not the cancelled draft", info.Value)
	}
}
