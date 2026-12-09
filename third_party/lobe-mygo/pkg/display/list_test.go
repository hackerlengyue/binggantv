package display

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func listTester(t *testing.T, active *ui.Signal[string], clicked *[]string, actions *int) *ui.Tester {
	t.Helper()
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20), s.Width(320)).Children(func() {
			List(ListProps{
				Active: active.Get,
				OnSelect: func(k string) {
					*clicked = append(*clicked, k)
					active.Set(k)
				},
				Items: []ListItem{
					{Key: "chat", Label: "Chat", Description: "Talk to agents", Icon: lucide.MessageSquare(), Extra: "12"},
					{Key: "files", Label: "Files", Actions: func() {
						pin := ui.ButtonBase().Label("Pin")
						pin.Style(s.Width(20), s.Height(20))
						pin.OnClick(func() { *actions++ })
					}},
					{Divider: true},
					{Key: "trash", Label: "Trash", Danger: true},
					{Key: "locked", Label: "Locked", Disabled: true},
				},
			})
		})
	}, 360, 300)
	tt.Frame()
	return tt
}

func TestListClicksAndActive(t *testing.T) {
	tk := theme.Light()
	active, clicked, actions := ui.NewSignal("chat"), []string{}, 0
	tt := listTester(t, active, &clicked, &actions)
	chat, _ := tt.AccessByRole(ui.RoleButton, "Chat")
	if got := testkit.PixelAt(tt, 360, chat.Bounds.X+4, chat.Bounds.Y+chat.Bounds.H/2); !testkit.Near(got, testkit.Over(tk.BgLayout, tk.FillSecondary)) {
		t.Errorf("active row %+v, want FillSecondary", got)
	}
	if chat.Bounds.W < 280-0.5 {
		t.Errorf("row %v wide, want the list's width", chat.Bounds.W)
	}
	desc, ok := tt.Find("Talk to agents")
	if want := chat.Bounds.X + 12 + 16 + 12; !ok || desc.X != want || desc.Y < chat.Bounds.Y+chat.Bounds.H/2-1 {
		t.Errorf("description %v, want under the label at x %v past the 16 DIP icon", desc, want)
	}
	extra, _ := tt.Find("12")
	if extra.X+extra.W < chat.Bounds.X+chat.Bounds.W-12-0.5 {
		t.Errorf("extra %v not at the row end %v", extra, chat.Bounds)
	}
	tt.Click("Trash")
	tt.Frame()
	tt.Click("Locked")
	tt.Frame()
	if len(clicked) != 1 || clicked[0] != "trash" || active.Peek() != "trash" {
		t.Errorf("clicked %q active %q", clicked, active.Peek())
	}
}

func TestListActionsShowOnHover(t *testing.T) {
	active, clicked, actions := ui.NewSignal(""), []string{}, 0
	tt := listTester(t, active, &clicked, &actions)
	if _, ok := tt.AccessByRole(ui.RoleButton, "Pin"); ok {
		t.Fatal("actions show while the row is not hovered")
	}
	files, _ := tt.AccessByRole(ui.RoleButton, "Files")
	tt.MoveTo(ui.Point{X: files.Bounds.X + 40, Y: files.Bounds.Y + files.Bounds.H/2})
	tt.Advance(time.Second)
	tt.Frame()
	pin, ok := tt.AccessByRole(ui.RoleButton, "Pin")
	if !ok {
		t.Fatal("no actions on hover")
	}
	if end := files.Bounds.X + files.Bounds.W - 8; pin.Bounds.X+pin.Bounds.W < end-0.5 || pin.Bounds.X+pin.Bounds.W > end+0.5 {
		t.Errorf("actions end at %v, want 8 DIPs from the row end %v", pin.Bounds.X+pin.Bounds.W, end)
	}
	tt.ClickAt(pin.Bounds.Center())
	tt.Frame()
	if actions != 1 || len(clicked) != 0 {
		t.Errorf("action clicks %d, row clicks %q: want the action alone", actions, clicked)
	}
}

func railTester(t *testing.T, collapse *ui.Signal[float32], width float32) *ui.Tester {
	t.Helper()
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Width(width)).Children(func() {
			List(ListProps{
				Active:    func() string { return "home" },
				Collapse:  collapse.Get,
				RailWidth: 53,
				Items: []ListItem{
					{Key: "home", Label: "Home", Icon: lucide.House()},
					{Key: "files", Label: "Files", Icon: lucide.Folder()},
					{Key: "rene", Label: "Rene Wang", Description: "Playing Cursor", Avatar: func() {
						ui.Box().Style(s.Width(36), s.Height(36), s.Background(s.RGB(20, 120, 220))).Label("avatar")
					}},
				},
			})
		})
	}, 400, 300)
	tt.Frame()
	tt.Frame()
	return tt
}

func glyphX(t *testing.T, tt *ui.Tester, bg s.Color, row ui.Rect) float32 {
	t.Helper()
	for x := row.X; x < row.X+row.W; x += 0.5 {
		if !testkit.Near(testkit.PixelAt(tt, 400, x, row.Y+row.H/2), bg) {
			return x
		}
	}
	t.Fatalf("no ink in %+v", row)
	return 0
}

func TestListCollapsedRailCentersSquareRows(t *testing.T) {
	tk := theme.Light()
	collapse := ui.NewSignal(float32(1))
	tt := railTester(t, collapse, 53)
	home, _ := tt.AccessByRole(ui.RoleButton, "Home")
	if home.Bounds.W != home.Bounds.H {
		t.Errorf("collapsed active row %+v, want a square", home.Bounds)
	}
	if mid := home.Bounds.X + home.Bounds.W/2; abs32(mid-26.5) > 0.5 {
		t.Errorf("collapsed row centered at %v, want 26.5", mid)
	}
	files, _ := tt.AccessByRole(ui.RoleButton, "Files")
	if x := glyphX(t, tt, tk.BgLayout, ui.Rect{X: 0, Y: files.Bounds.Y, W: 53, H: files.Bounds.H}); abs32(x-18.5) > 1.5 {
		t.Errorf("collapsed icon starts at %v, want centered at 18.5", x)
	}
	av, _ := tt.Find("avatar")
	if abs32(av.X-8.5) > 0.5 {
		t.Errorf("collapsed avatar at %v, want centered at 8.5", av.X)
	}
	rene, _ := tt.AccessByRole(ui.RoleButton, "Rene Wang")
	if got := testkit.Ink(tt, 400, ui.Rect{X: 46, Y: rene.Bounds.Y, W: 7, H: rene.Bounds.H}, tk.BgLayout); !testkit.Near(got, tk.BgLayout) {
		t.Errorf("collapsed rail shows ink %+v beside the avatar: want the label gone", got)
	}
}

func TestListCollapseMovesRowsAlongTheWay(t *testing.T) {
	collapse := ui.NewSignal(float32(0))
	tt := railTester(t, collapse, 300)
	av, _ := tt.Find("avatar")
	open := av.X
	collapse.Set(0.5)
	tt.Frame()
	tt.Frame()
	av, _ = tt.Find("avatar")
	half := av.X
	if open != 12 {
		t.Errorf("avatar at %v open, want 12", open)
	}
	if abs32(half-(12+(8.5-12)*0.5)) > 0.5 {
		t.Errorf("avatar halfway at %v, want %v", half, 12+(8.5-12)*0.5)
	}
	home, _ := tt.AccessByRole(ui.RoleButton, "Home")
	if home.Bounds.W >= 300 || home.Bounds.W <= home.Bounds.H {
		t.Errorf("active row halfway %+v, want narrowing toward a square", home.Bounds)
	}
}

func TestListCurrentItemTruncatedTooltipAndRTLActions(t *testing.T) {
	longLabel := "Extremely Long Navigation Item Label That Should Truncate"
	active := ui.NewSignal("a")
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Width(160), s.Padding(8)).Children(func() {
			List(ListProps{
				Active: active.Get,
				Items: []ListItem{
					{
						Key:        "a",
						Label:      longLabel,
						ShowAction: true,
						Avatar: func() {
							ui.Box().Label("lead").Style(s.Width(16), s.Height(16))
						},
						Actions: func() {
							ui.ButtonBase().Label("Act").Style(s.Width(20), s.Height(20))
						},
					},
					{Key: "b", Label: "Second"},
				},
			})
		})
	}, 200, 140)

	// Active row exposes aria-current="true" (CurrentItem).
	if info, ok := tt.AccessByRole(ui.RoleButton, longLabel); !ok || info.Current != ui.CurrentItem {
		t.Errorf("active row Current = %v (ok=%v), want CurrentItem", info.Current, ok)
	}
	active.Set("b")
	tt.Frame()
	if info, ok := tt.AccessByRole(ui.RoleButton, longLabel); !ok || info.Current != ui.CurrentNone {
		t.Errorf("inactive row Current = %v (ok=%v), want CurrentNone", info.Current, ok)
	}
	if info, ok := tt.AccessByRole(ui.RoleButton, "Second"); !ok || info.Current != ui.CurrentItem {
		t.Errorf("newly active row Current = %v (ok=%v), want CurrentItem", info.Current, ok)
	}

	// Truncated label shows tooltip on hover.
	lbl, ok := tt.Find(longLabel)
	if !ok {
		t.Fatal("longLabel not found")
	}
	tt.MoveTo(lbl.Center())
	tt.Advance(time.Second)
	tt.Frame()
	if _, ok := tt.AccessByRole(ui.RoleTooltip, ""); !ok {
		t.Errorf("expected TooltipTruncated tooltip for list item label")
	}

	// In RTL, Actions sit at the inline-end (left) edge and do not overlap the leading avatar (right).
	tt.SetDirection(ui.RightToLeft)
	tt.Frame()
	lead, ok1 := tt.Find("lead")
	act, ok2 := tt.Find("Act")
	if !ok1 || !ok2 {
		t.Fatalf("lead (%v) or Act (%v) not found in RTL", ok1, ok2)
	}
	if act.X+act.W > lead.X {
		t.Errorf("RTL actions %+v overlap or sit to the right of leading avatar %+v", act, lead)
	}
}

func abs32(v float32) float32 {
	if v < 0 {
		return -v
	}
	return v
}
