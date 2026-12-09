package feedback

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func alertTester(t *testing.T, title string, p AlertProps) *ui.Tester {
	t.Helper()
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Width(400)).Children(func() {
			Alert(title, p)
			ui.Text("after")
		})
	}, 400, 300)
}

func TestAlertSoftTintsByType(t *testing.T) {
	tk := theme.Light()
	for _, c := range []struct {
		typ    AlertType
		accent s.Color
		share  float32
	}{{Info, tk.Info, 0.05}, {Success, tk.Success, 0.05}, {Warning, tk.Warning, 0.05}, {Error, tk.Error, 0.05}, {Secondary, tk.TextSecondary, 0.04}} {
		tt := alertTester(t, "Saved", AlertProps{Type: c.typ})
		want := theme.Mix(tk.BgContainer, c.accent, c.share)
		if got := testkit.PixelAt(tt, 400, 200, 4); !testkit.Near(got, want) {
			t.Errorf("type %v: background %+v, want %+v", c.typ, got, want)
		}
	}
}

func TestAlertLaysOutIconTitleAndDescription(t *testing.T) {
	tt := alertTester(t, "Saved", AlertProps{})
	if r, _ := tt.Find("Saved"); r.X != 12+16+10 || r.Y != 10 {
		t.Errorf("title at %+v, want after a 16 DIP icon at (38, 10)", r)
	}
	tt = alertTester(t, "Saved", AlertProps{NoIcon: true})
	if r, _ := tt.Find("Saved"); r.X != 12 {
		t.Errorf("title without icon at x %v, want 12", r.X)
	}
	tt = alertTester(t, "Saved", AlertProps{Description: "Your draft is safe."})
	title, _ := tt.Find("Saved")
	desc, ok := tt.Find("Your draft is safe.")
	if title.X != 14+18+10 || title.Y != 12 {
		t.Errorf("detailed title at %+v, want after an 18 DIP icon at (42, 12)", title)
	}
	if !ok || desc.X != title.X || desc.Y < title.Y+title.H {
		t.Errorf("description at %+v, want under the title %+v", desc, title)
	}
}

func TestAlertOutlinedAndPlainHaveNoFill(t *testing.T) {
	tk := theme.Light()
	for _, v := range []AlertVariant{Outlined, Plain} {
		tt := alertTester(t, "Saved", AlertProps{Variant: v})
		if got := testkit.PixelAt(tt, 400, 200, 4); !testkit.Near(got, tk.BgLayout) {
			t.Errorf("variant %v: background %+v, want none", v, got)
		}
	}
	tt := alertTester(t, "Saved", AlertProps{Variant: Outlined})
	if got, want := testkit.PixelAt(tt, 400, 200, 0.5), testkit.Over(tk.BgLayout, tk.BorderSecondary); !testkit.Near(got, want) {
		t.Errorf("outlined edge %+v, want BorderSecondary %+v", got, want)
	}
}

func TestAlertCloses(t *testing.T) {
	closed := ui.NewSignal(false)
	tt := alertTester(t, "Saved", AlertProps{Closed: closed})
	info, ok := tt.AccessByRole(ui.RoleButton, "Close")
	if !ok {
		t.Fatal("no Close button")
	}
	tt.ClickAt(ui.Point{X: info.Bounds.X + info.Bounds.W/2, Y: info.Bounds.Y + info.Bounds.H/2})
	tt.Advance(time.Second)
	tt.Frame()
	if !closed.Peek() {
		t.Fatal("close did not set Closed")
	}
	if tt.HasText("Saved") {
		t.Error("closed alert still shows")
	}
	if r, _ := tt.Find("after"); r.Y != 0 {
		t.Errorf("content after a closed alert at y %v, want 0", r.Y)
	}
	if _, ok := alertTester(t, "Saved", AlertProps{}).AccessByRole(ui.RoleButton, "Close"); ok {
		t.Error("alert without Closed shows a close button")
	}
}

func TestAlertFollowsItsDescriptionText(t *testing.T) {
	desc := ui.NewSignal("")
	tt := alertTester(t, "Saved", AlertProps{DescriptionText: desc.Get})
	desc.Set("Your draft is safe.")
	tt.Frame()
	if !tt.HasText("Your draft is safe.") {
		t.Errorf("description did not follow its source: %q", tt.Texts())
	}
}

func TestSelectableAlertCopiesItsText(t *testing.T) {
	for _, text := range []string{"Install failed", "exit status 1: disk is full"} {
		tt := alertTester(t, "Install failed", AlertProps{Type: Error, Description: "exit status 1: disk is full", Selectable: true})
		r, ok := tt.Find(text)
		if !ok {
			t.Fatalf("no %q", text)
		}
		tt.RightClickAt(ui.Point{X: r.X + r.W/2, Y: r.Y + r.H/2})
		if err := tt.ChooseMenuItem("Select All"); err != nil {
			t.Fatalf("%q: %v (menu %q)", text, err, tt.Menu())
		}
		tt.RightClickAt(ui.Point{X: r.X + r.W/2, Y: r.Y + r.H/2})
		if err := tt.ChooseMenuItem("Copy"); err != nil {
			t.Fatal(err)
		}
		if tt.Clipboard() != text {
			t.Errorf("copied %q, want %q", tt.Clipboard(), text)
		}
	}
}

func TestAlertTextIsNotSelectableByDefault(t *testing.T) {
	tt := alertTester(t, "Saved", AlertProps{Description: "All changes are stored."})
	r, _ := tt.Find("Saved")
	tt.RightClickAt(ui.Point{X: r.X + r.W/2, Y: r.Y + r.H/2})
	if err := tt.ChooseMenuItem("Copy"); err == nil {
		t.Error("a plain alert offered to copy its text")
	}
}

func TestAlertRoleByType(t *testing.T) {
	for _, c := range []struct {
		typ  AlertType
		role ui.AccessRole
	}{
		{Info, ui.RoleStatus}, {Success, ui.RoleStatus}, {Secondary, ui.RoleStatus},
		{Warning, ui.RoleAlert}, {Error, ui.RoleAlert},
	} {
		tt := alertTester(t, "Saved", AlertProps{Type: c.typ})
		if _, ok := tt.AccessByRole(c.role, ""); !ok {
			t.Errorf("type %v: no live region of role %v", c.typ, c.role)
		}
	}
}

func TestAlertCloseButtonMirrorsRightToLeft(t *testing.T) {
	for _, c := range []struct {
		dir  ui.Direction
		name string
	}{{ui.LeftToRight, "left to right"}, {ui.RightToLeft, "right to left"}} {
		tt := alertTester(t, "Saved", AlertProps{Closed: ui.NewSignal(false)})
		tt.SetDirection(c.dir)
		tt.Frame()
		root, ok := tt.AccessByRole(ui.RoleStatus, "")
		if !ok {
			t.Fatalf("%s: no alert", c.name)
		}
		closeInfo, ok := tt.AccessByRole(ui.RoleButton, "Close")
		if !ok {
			t.Fatalf("%s: no Close button", c.name)
		}
		// 12 DIPs of padding the 32 DIP button pulls 4 DIPs back into, at
		// whichever side the line ends.
		var inset float32
		if c.dir == ui.LeftToRight {
			inset = root.Bounds.X + root.Bounds.W - (closeInfo.Bounds.X + closeInfo.Bounds.W)
		} else {
			inset = closeInfo.Bounds.X - root.Bounds.X
		}
		if inset != 8 {
			t.Errorf("%s: Close sits %v DIPs from the alert's end, want 8 (alert %+v, close %+v)",
				c.name, inset, root.Bounds, closeInfo.Bounds)
		}
	}
}
