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

// scrollableTabsTester shows eight tabs in a 200-DIP strip, wider than
// the room they have, scrolled as Scrollable says.
func scrollableTabsTester(t *testing.T, sel *ui.Signal[int], state *ui.ScrollState) *ui.Tester {
	t.Helper()
	labels := []string{"Alpha", "Bravo", "Charlie", "Delta", "Echo", "Foxtrot", "Golf", "Hotel"}
	items := make([]TabItem, len(labels))
	for i, label := range labels {
		items[i] = TabItem{Label: label}
	}
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(10), s.Width(220)).Children(func() {
			Tabs(sel, TabsProps{Items: items, Scrollable: true, ScrollState: state}, func(i int) {
				ui.Text("Panel " + labels[i])
			})
		})
	}, 240, 200)
	tt.Frame()
	return tt
}

func TestScrollableTabsReachOverflowWithWheelAndDrag(t *testing.T) {
	sel := ui.NewSignal(0)
	state := ui.NewScrollState()
	tt := scrollableTabsTester(t, sel, state)
	if maxX := state.MaxX(); maxX <= 0 {
		t.Fatalf("the tabs do not overflow: MaxX %v", maxX)
	}
	first := tabBox(t, tt, "Alpha")
	if last, ok := tt.AccessByRole(ui.RoleTab, "Hotel"); !ok || last.Bounds.W != 0 {
		t.Fatalf("the last tab %+v, want it out of view", last)
	}
	if err := tt.Click("Hotel"); err == nil {
		t.Fatal("clicked a tab out of view")
	}

	// The wheel turned up and down scrolls the strip sideways, and
	// chooses nothing.
	tt.Wheel(first.Center(), 0, 5000, false, 0)
	if sel.Peek() != 0 {
		t.Errorf("the wheel chose tab %d", sel.Peek())
	}
	if x, maxX := state.X(), state.MaxX(); x != maxX {
		t.Errorf("the wheel scrolled to %v, want the end %v", x, maxX)
	}
	if last, _ := tt.AccessByRole(ui.RoleTab, "Hotel"); last.Bounds.W <= 0 {
		t.Errorf("the last tab %+v after the wheel, want it shown", last)
	}
	if err := tt.Click("Hotel"); err != nil {
		t.Fatalf("clicking the last tab reached by the wheel: %v", err)
	}
	if sel.Peek() != 7 {
		t.Errorf("the last tab chosen is %d, want 7", sel.Peek())
	}

	// A drag pans the strip and chooses nothing, even back over the tab
	// it started on.
	tt.Wheel(first.Center(), 0, -5000, false, 0)
	if x := state.X(); x != 0 {
		t.Fatalf("the wheel scrolled back to %v, want 0", x)
	}
	start := tabBox(t, tt, "Bravo").Center()
	tt.PressButton(start, 0, 1)
	tt.MoveTo(ui.Point{X: start.X - 40, Y: start.Y})
	if x := state.X(); x < 39.5 || x > 40.5 {
		t.Errorf("a 40-DIP drag left scrolled to %v, want 40", x)
	}
	tt.MoveTo(start)
	tt.ReleaseButton(start, 0)
	if sel.Peek() != 7 {
		t.Errorf("the drag chose tab %d, want 7", sel.Peek())
	}
	if x := state.X(); x != 0 {
		t.Errorf("the drag back left the strip at %v, want 0", x)
	}

	// A long drag reaches the end too.
	tt.PressButton(ui.Point{X: 150, Y: start.Y}, 0, 1)
	tt.MoveTo(ui.Point{X: -250, Y: start.Y})
	if x, maxX := state.X(), state.MaxX(); x != maxX {
		t.Errorf("a long drag left the strip at %v, want the end %v", x, maxX)
	}
	tt.ReleaseButton(ui.Point{X: -250, Y: start.Y}, 0)
	if sel.Peek() != 7 {
		t.Errorf("the long drag chose tab %d, want 7", sel.Peek())
	}
}

func TestScrollableTabsKeyboardRevealsFocusedTab(t *testing.T) {
	sel := ui.NewSignal(0)
	state := ui.NewScrollState()
	tt := scrollableTabsTester(t, sel, state)
	if err := tt.Click("Alpha"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	for range 7 {
		tt.Key(0, ui.KeyRight)
	}
	tt.Frame()
	if sel.Peek() != 7 {
		t.Fatalf("the keyboard chose tab %d, want 7", sel.Peek())
	}
	info, ok := tt.AccessByRole(ui.RoleTab, "Hotel")
	if !ok || !info.Focused {
		t.Fatalf("the last tab %+v, want it focused", info)
	}
	if info.Bounds.W <= 0 {
		t.Errorf("the focused tab is out of view: %+v, strip at %v", info.Bounds, state.X())
	}
	if err := tt.Click("Hotel"); err != nil {
		t.Errorf("clicking the tab the keyboard revealed: %v", err)
	}
}

func TestScrollableTabsDefaultsKeepThePlainStrip(t *testing.T) {
	sel := ui.NewSignal(0)
	tt := tabsTester(t, sel, TabsProps{})
	alpha := tabBox(t, tt, "Chat")
	files := tabBox(t, tt, "Files")
	if files.X <= alpha.X {
		t.Errorf("Chat at %v, Files at %v: want them side by side", alpha.X, files.X)
	}
	if err := tt.Click("Files"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if sel.Peek() != 1 {
		t.Errorf("the plain tabs chose %d, want 1", sel.Peek())
	}
}

// TestScrollableTabsPressKeepsTheStripWhereItIs presses a tab the strip
// shows in part without choosing it by moving: a press focuses the tab,
// and only a keyboard focus may scroll it into view.
func TestScrollableTabsPressKeepsTheStripWhereItIs(t *testing.T) {
	sel := ui.NewSignal(7)
	state := ui.NewScrollState()
	tt := scrollableTabsTester(t, sel, state)
	state.ScrollTo(25, 0)
	tt.Frame()
	if x := state.X(); x < 24.5 || x > 25.5 {
		t.Fatalf("the strip is at %v, want 25", x)
	}
	alpha := tabBox(t, tt, "Alpha")
	p := alpha.Center()
	tt.PressButton(p, 0, 1)
	if x := state.X(); x < 24.5 || x > 25.5 {
		t.Errorf("the press moved the strip to %v, want it at 25", x)
	}
	// A move too short to drag is a click, and the strip stays put.
	tt.MoveTo(ui.Point{X: p.X + 3, Y: p.Y})
	tt.ReleaseButton(ui.Point{X: p.X + 3, Y: p.Y}, 0)
	if sel.Peek() != 0 {
		t.Errorf("the press chose tab %d, want Alpha (0)", sel.Peek())
	}
	if x := state.X(); x < 24.5 || x > 25.5 {
		t.Errorf("after the click the strip is at %v, want 25", x)
	}
}

// TestScrollableTabsPaddingDragKeepsTheFirstEnter drags from the strip's
// padding, which clicks nothing, then activates a tab from the keyboard:
// the drag left no latch to swallow the first Enter.
func TestScrollableTabsPaddingDragKeepsTheFirstEnter(t *testing.T) {
	sel := ui.NewSignal(0)
	state := ui.NewScrollState()
	tt := scrollableTabsTester(t, sel, state)
	alpha, bravo := tabBox(t, tt, "Alpha"), tabBox(t, tt, "Bravo")
	// A point between the two tabs, off their boxes: the press comes to
	// the strip around them, which pans and clicks nothing.
	start := ui.Point{X: (alpha.X + alpha.W + bravo.X) / 2, Y: alpha.Y + alpha.H/2}
	tt.PressButton(start, 0, 1)
	tt.MoveTo(ui.Point{X: start.X - 40, Y: start.Y})
	if x := state.X(); x < 39.5 || x > 40.5 {
		t.Fatalf("a 40-DIP drag from the padding scrolled to %v, want 40", x)
	}
	tt.ReleaseButton(ui.Point{X: start.X - 40, Y: start.Y}, 0)
	if sel.Peek() != 0 {
		t.Fatalf("the drag from the padding chose tab %d, want Alpha (0)", sel.Peek())
	}
	// The keyboard moves to Bravo: its first Enter chooses it.
	if err := tt.Focus("Bravo"); err != nil {
		t.Fatal(err)
	}
	tt.Key(0, ui.KeyEnter)
	if sel.Peek() != 1 {
		t.Errorf("the first Enter after the drag chose tab %d, want Bravo (1)", sel.Peek())
	}
}

// onChangeTabsTester builds nav's tabs in a 220-DIP column and counts the
// OnChange of the List TabsBase gives, as the plain tabs fire it.
func onChangeTabsTester(t *testing.T, sel *ui.Signal[int], labels []string, scrollable bool, changes *int) *ui.Tester {
	t.Helper()
	items := make([]TabItem, len(labels))
	for i, label := range labels {
		items[i] = TabItem{Label: label}
	}
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(10), s.Width(220)).Children(func() {
			tabs(sel, TabsProps{Items: items, Scrollable: scrollable, ScrollState: ui.NewScrollState()}, nil, func(parts *ui.TabsParts) {
				parts.List.OnChange(func() { *changes++ })
			})
		})
	}, 240, 200)
	tt.Frame()
	return tt
}

// TestScrollableTabsClickFiresListOnChange clicks a tab in a strip that
// scrolls: the guarded click chooses it through the list, whose OnChange
// fires as the plain tabs' click fires it.
func TestScrollableTabsClickFiresListOnChange(t *testing.T) {
	sel := ui.NewSignal(0)
	changes := 0
	labels := []string{"Alpha", "Bravo", "Charlie", "Delta", "Echo", "Foxtrot", "Golf", "Hotel"}
	tt := onChangeTabsTester(t, sel, labels, true, &changes)
	if err := tt.Click("Bravo"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if sel.Peek() != 1 {
		t.Fatalf("the click chose tab %d, want 1", sel.Peek())
	}
	if changes != 1 {
		t.Errorf("the click fired List.OnChange %d times, want 1", changes)
	}
}

// TestPlainTabsClickFiresListOnChange is the same click on the plain tabs,
// which must fire the same one.
func TestPlainTabsClickFiresListOnChange(t *testing.T) {
	sel := ui.NewSignal(0)
	changes := 0
	tt := onChangeTabsTester(t, sel, []string{"Alpha", "Bravo", "Charlie"}, false, &changes)
	if err := tt.Click("Bravo"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if sel.Peek() != 1 {
		t.Fatalf("the click chose tab %d, want 1", sel.Peek())
	}
	if changes != 1 {
		t.Errorf("the click fired List.OnChange %d times, want 1", changes)
	}
}
