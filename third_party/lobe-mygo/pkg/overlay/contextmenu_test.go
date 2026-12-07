package overlay

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func TestContextMenuOpensOnRightClick(t *testing.T) {
	var chosen []string
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			target := ui.Box().Style(s.Width(200), s.Height(100)).Label("file")
			ContextMenu(target, DropdownMenuProps{
				Items: []MenuItem{{Key: "rename", Label: "Rename"}, {Key: "delete", Label: "Delete", Danger: true}},
				OnChoose: func(k string) {
					chosen = append(chosen, k)
				},
			})
		})
	}, 400, 300)
	if tt.HasText("Rename") {
		t.Fatal("menu shows before a right click")
	}
	tt.RightClickAt(ui.Point{X: 120, Y: 70})
	tt.Advance(time.Second)
	r, ok := tt.Find("Rename")
	if !ok {
		t.Fatalf("no menu after right click: %q", tt.Texts())
	}
	if r.X < 120 || r.Y < 70 {
		t.Errorf("menu at %+v, want it where the click was", r)
	}
	tt.Click("Delete")
	tt.Advance(time.Second)
	if len(chosen) != 1 || chosen[0] != "delete" || tt.HasText("Rename") {
		t.Errorf("chosen %q, texts %q", chosen, tt.Texts())
	}
}

func TestContextMenuPreservesKeyboardFocusAcrossItemsSourceUpdate(t *testing.T) {
	label := ui.NewSignal("Rename")
	var chosen []string
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			target := ui.Box().Focusable().Style(s.Width(200), s.Height(100)).Label("file")
			ContextMenu(target, DropdownMenuProps{
				ItemsSource: func() []MenuItem {
					return []MenuItem{
						{Key: "rename", Label: label.Get()},
						{Key: "delete", Label: "Delete"},
					}
				},
				OnChoose: func(k string) { chosen = append(chosen, k) },
			})
		})
	}, 400, 300)

	tt.Key(0, ui.KeyTab)
	tt.Key(ui.Shift, ui.KeyF10)
	tt.Advance(time.Second)
	if !tt.HasText("Rename") {
		t.Fatalf("context menu did not open via keyboard: %q", tt.Texts())
	}
	label.Set("Renommer")
	tt.Frame()
	if !tt.HasText("Renommer") {
		t.Fatalf("label did not update: %q", tt.Texts())
	}
	tt.Key(0, ui.KeyEnter)
	tt.Advance(time.Second)
	if len(chosen) != 1 || chosen[0] != "rename" {
		t.Fatalf("chosen = %v, want [rename]", chosen)
	}
}
