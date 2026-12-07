package action

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
)

func TestCopyButtonCopiesAndConfirms(t *testing.T) {
	tt := testkit.NewTester(t, testkit.Centered(func() { CopyButton("npm i @lobehub/ui", CopyButtonProps{}) }), 300, 100)
	info, ok := tt.AccessByRole(ui.RoleButton, "Copy")
	if !ok {
		t.Fatal("no Copy button")
	}
	tt.ClickAt(ui.Point{X: info.Bounds.X + info.Bounds.W/2, Y: info.Bounds.Y + info.Bounds.H/2})
	tt.Frame()
	if got := tt.Clipboard(); got != "npm i @lobehub/ui" {
		t.Errorf("clipboard %q", got)
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "Copied"); !ok {
		t.Error("button does not say Copied after copying")
	}
	tt.Advance(2100 * time.Millisecond)
	tt.Frame()
	if _, ok := tt.AccessByRole(ui.RoleButton, "Copy"); !ok {
		t.Error("button still says Copied after 2 seconds")
	}
}

func TestCopyButtonCopiesTheContentAtClickTime(t *testing.T) {
	content := ui.NewSignal("first")
	tt := testkit.NewTester(t, testkit.Centered(func() { CopyButton(content, CopyButtonProps{}) }), 300, 100)
	content.Set("second")
	tt.Frame()
	if err := tt.Click("Copy"); err != nil {
		t.Fatal(err)
	}
	if got := tt.Clipboard(); got != "second" {
		t.Errorf("clipboard %q, want the content read at the click", got)
	}
}

func TestCopyButtonTimerStopsOnUnmount(t *testing.T) {
	show := ui.NewSignal(true)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ui.Show(show.Get, func() { CopyButton("x", CopyButtonProps{}) })
	}), 300, 100)
	if err := tt.Click("Copy"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if tt.Timers() == 0 {
		t.Fatal("no timer running after the copy")
	}
	show.Set(false)
	tt.Frame()
	if n := tt.Timers(); n != 0 {
		t.Errorf("%d timers left after unmount, want the copied timer cancelled", n)
	}
	tt.Advance(3 * time.Second)
	tt.Frame()
}
