package nav

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func tabsTester(t *testing.T, sel *ui.Signal[int], p TabsProps) *ui.Tester {
	t.Helper()
	p.Items = []TabItem{{Label: "Chat"}, {Label: "Files"}, {Label: "Settings"}, {Label: "Billing", Disabled: true}}
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20), s.Width(400)).Children(func() {
			Tabs(sel, p, func(i int) { ui.Text("Panel " + p.Items[i].Label) })
		})
	}, 440, 200)
	tt.Frame()
	return tt
}

func TestTabsChooseAndShowPanel(t *testing.T) {
	sel := ui.NewSignal(0)
	tt := tabsTester(t, sel, TabsProps{})
	if !tt.HasText("Panel Chat") {
		t.Fatalf("texts %q", tt.Texts())
	}
	if err := tt.Click("Files"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	tt.Frame()
	if sel.Peek() != 1 || !tt.HasText("Panel Files") || tt.HasText("Panel Chat") {
		t.Errorf("after clicking Files: sel %d texts %q", sel.Peek(), tt.Texts())
	}
	_ = tt.Click("Billing")
	tt.Frame()
	if sel.Peek() != 1 {
		t.Errorf("a disabled tab was chosen: %d", sel.Peek())
	}
}

func TestTabsIndicatorSlides(t *testing.T) {
	tk := theme.Light()
	sel := ui.NewSignal(0)
	tt := tabsTester(t, sel, TabsProps{})
	tt.Advance(time.Second)
	tt.Frame()
	chat, files, settings := tabBox(t, tt, "Chat"), tabBox(t, tt, "Files"), tabBox(t, tt, "Settings")
	under := func(r ui.Rect) s.Color { return testkit.PixelAt(tt, 440, r.X+2, r.Y+r.H/2) }
	if !testkit.Near(under(chat), tk.BgElevated) {
		t.Errorf("rounded indicator under Chat %+v, want BgElevated", under(chat))
	}
	if err := tt.Click("Settings"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(80 * time.Millisecond)
	tt.Frame()
	gap := func() s.Color { return testkit.PixelAt(tt, 440, files.X+files.W+2, files.Y+files.H/2) }
	if !testkit.Near(gap(), tk.BgElevated) {
		t.Errorf("80 ms into the move, between Files and Settings %+v: want the indicator sliding across", gap())
	}
	tt.Advance(time.Second)
	tt.Frame()
	if !testkit.Near(under(settings), tk.BgElevated) || testkit.Near(under(chat), tk.BgElevated) || testkit.Near(gap(), tk.BgElevated) {
		t.Error("indicator did not settle under Settings")
	}
}

func TestTabsSquareUnderline(t *testing.T) {
	tk := theme.Light()
	sel := ui.NewSignal(1)
	tt := tabsTester(t, sel, TabsProps{Variant: TabsSquare})
	tt.Advance(time.Second)
	tt.Frame()
	files := tabBox(t, tt, "Files")
	if got := testkit.PixelAt(tt, 440, files.X+files.W/2, files.Y+files.H-1); !testkit.Near(got, tk.Primary) {
		t.Errorf("square underline under Files %+v, want Primary", got)
	}
}

func TestTabsReactiveLabelAndDisabled(t *testing.T) {
	sel := ui.NewSignal(0)
	label := ui.NewSignal("Beta")
	off := ui.NewSignal(false)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20), s.Width(400)).Children(func() {
			Tabs(sel, TabsProps{Items: []TabItem{
				{Label: "Alpha"},
				{Label: "Writes", LabelText: label.Get, DisabledWhen: off.Get},
			}}, func(i int) { ui.Text("Panel " + []string{"Alpha", "Beta"}[i]) })
		})
	}, 440, 200)
	tt.Frame()
	if _, ok := tt.AccessByRole(ui.RoleTab, "Beta"); !ok {
		t.Fatalf("no tab named by LabelText: texts %q", tt.Texts())
	}
	label.Set("Gamma")
	tt.Frame()
	if _, ok := tt.AccessByRole(ui.RoleTab, "Gamma"); !ok {
		t.Errorf("LabelText change did not reach the tab: texts %q", tt.Texts())
	}
	off.Set(true)
	tt.Frame()
	if info, ok := tt.AccessByRole(ui.RoleTab, "Gamma"); !ok || !info.Disabled {
		t.Errorf("DisabledWhen did not disable the tab: ok %v disabled %v", ok, info.Disabled)
	}
	_ = tt.Click("Gamma")
	tt.Frame()
	if sel.Peek() != 0 {
		t.Errorf("a tab disabled by DisabledWhen was chosen: %d", sel.Peek())
	}
	off.Set(false)
	tt.Frame()
	if info, ok := tt.AccessByRole(ui.RoleTab, "Gamma"); !ok || info.Disabled {
		t.Errorf("DisabledWhen did not enable the tab again: ok %v disabled %v", ok, info.Disabled)
	}
	if err := tt.Click("Gamma"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if sel.Peek() != 1 {
		t.Errorf("a tab enabled again was not chosen: %d", sel.Peek())
	}
}

func tabBox(t *testing.T, tt *ui.Tester, name string) ui.Rect {
	t.Helper()
	info, ok := tt.AccessByRole(ui.RoleTab, name)
	if !ok {
		t.Fatalf("no tab %q", name)
	}
	return info.Bounds
}

func TestTabsVerticalSquareRightToLeftSeam(t *testing.T) {
	tk := theme.Light()
	sel := ui.NewSignal(0)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20), s.Width(400)).Children(func() {
			Tabs(sel, TabsProps{
				Vertical: true,
				Variant:  TabsSquare,
				Items:    []TabItem{{Label: "Chat"}, {Label: "Files"}},
			}, func(i int) { ui.Text("Panel") })
		})
	}, 440, 200)
	tt.SetDirection(ui.RightToLeft)
	tt.Advance(time.Second)
	chat := tabBox(t, tt, "Chat")
	cy := chat.Y + chat.H/2
	if got := testkit.PixelAt(tt, 440, chat.X+1, cy); !testkit.Near(got, tk.Primary) {
		t.Errorf("seam at the tab's left %+v, want Primary right to left", got)
	}
	if got := testkit.PixelAt(tt, 440, chat.X+chat.W-1, cy); testkit.Near(got, tk.Primary) {
		t.Errorf("seam at the tab's right %+v, want it gone right to left", got)
	}
}

// TestTabsVerticalSquareSeamFollowsARootDirectionFlip pins the vertical square
// tabs' seam to the side the tabs end on when the root alone turns right to
// left: the window stays left to right, and a direction read off the build
// context would leave the seam at the window's side. It samples a tab that is
// not chosen, away from the chosen tab's indicator.
func TestTabsVerticalSquareSeamFollowsARootDirectionFlip(t *testing.T) {
	tk := theme.Light()
	sel := ui.NewSignal(0)
	var root ui.Element
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		root = ui.Current().Root()
		ui.Column().Style(s.Padding(20), s.Width(400)).Children(func() {
			Tabs(sel, TabsProps{
				Vertical: true,
				Variant:  TabsSquare,
				Items:    []TabItem{{Label: "Chat"}, {Label: "Files"}},
			}, func(i int) { ui.Text("Panel") })
		})
	}, 440, 200)
	tt.Frame()
	seam := func(files ui.Rect, left bool) s.Color {
		x := files.X + 0.5
		if !left {
			x = files.X + files.W - 0.5
		}
		return testkit.PixelAt(tt, 440, x, files.Y+files.H-3)
	}
	files := tabBox(t, tt, "Files")
	if got := seam(files, false); !testkit.Near(got, tk.BorderSecondary) {
		t.Fatalf("seam at the tab's right %+v, want BorderSecondary left to right", got)
	}

	// The window still reads left to right; the root alone turns.
	root.Direction(ui.RightToLeft)
	tt.Frame()
	files = tabBox(t, tt, "Files")
	if got := seam(files, true); !testkit.Near(got, tk.BorderSecondary) {
		t.Errorf("seam at the tab's left %+v, want BorderSecondary on the root's flip", got)
	}
	if got := seam(files, false); testkit.Near(got, tk.BorderSecondary) {
		t.Errorf("seam at the tab's right %+v, want it gone on the root's flip", got)
	}
}
