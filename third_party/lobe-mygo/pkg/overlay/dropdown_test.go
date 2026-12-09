package overlay

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

var menuItems = []MenuItem{
	{Key: "rename", Label: "Rename", Hotkey: "f2"},
	{Key: "duplicate", Label: "Duplicate", Extra: "x2"},
	{Key: "share", Label: "Share", Disabled: true},
	{Divider: true},
	{Key: "delete", Label: "Delete", Danger: true},
}

func menuTester(t *testing.T, open *ui.Signal[bool], chosen *[]string) *ui.Tester {
	t.Helper()
	return testkit.NewTester(t, testkit.Centered(func() {
		ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			DropdownMenu(open, DropdownMenuProps{
				Items: menuItems,
				OnChoose: func(key string) {
					*chosen = append(*chosen, key)
				},
			}, func(t ui.Element) {
				t.Style(s.Padding(6, 12)).Children(func() { ui.Text("Actions") })
			})
		})
	}), 400, 400)
}

func clickText(t *testing.T, tt *ui.Tester, s string) {
	t.Helper()
	if err := tt.Click(s); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
}

func TestDropdownMenuOpensBelowTriggerAndReportsTheChoice(t *testing.T) {
	open := ui.NewSignal(false)
	var chosen []string
	tt := menuTester(t, open, &chosen)
	if tt.HasText("Rename") {
		t.Fatal("items show while closed")
	}
	trigger, _ := tt.Find("Actions")
	center := ui.Point{X: trigger.X + trigger.W/2, Y: trigger.Y + trigger.H/2}
	tt.Press(center, 0)
	tt.Release(center)
	tt.Advance(time.Second)
	if !open.Peek() {
		t.Fatal("pressing the trigger did not open the menu")
	}
	first, ok := tt.Find("Rename")
	if !ok {
		t.Fatal("no items while open")
	}
	if first.Y < trigger.Y+trigger.H+6 {
		t.Errorf("first item at %+v, want below the trigger %+v past the gap", first, trigger)
	}
	tk := theme.Light()
	rowEnd := first.X + 220 - 2*(4+12)
	key, ok := tt.Find("F2")
	if capEnd := key.X + key.W + 8; !ok || capEnd < rowEnd+7-0.5 || capEnd > rowEnd+7+0.5 {
		t.Errorf("hotkey F2 at %+v (shown %v), want its cap 5 DIPs from the row edge, as far as above and below it", key, ok)
	}
	if got := testkit.PixelAt(tt, 400, key.X-4, key.Y+key.H/2); !testkit.Near(got, testkit.Over(tk.BgElevated, tk.FillTertiary)) {
		t.Errorf("behind the hotkey %+v, want a filled key cap", got)
	}
	dup, _ := tt.Find("Duplicate")
	extra, ok := tt.Find("x2")
	if !ok || extra.X+extra.W < rowEnd-0.5 || extra.X+extra.W > rowEnd+0.5 {
		t.Errorf("extra at %+v (shown %v), want flush with the row end %v after %+v", extra, ok, rowEnd, dup)
	}
	clickText(t, tt, "Duplicate")
	if len(chosen) != 1 || chosen[0] != "duplicate" {
		t.Errorf("chosen = %v, want [duplicate]", chosen)
	}
	if open.Peek() {
		t.Error("choosing an item did not close the menu")
	}
}

func TestDropdownMenuIgnoresDisabledItems(t *testing.T) {
	open := ui.NewSignal(true)
	var chosen []string
	tt := menuTester(t, open, &chosen)
	tt.Advance(time.Second)
	clickText(t, tt, "Share")
	if len(chosen) != 0 {
		t.Errorf("disabled item chosen: %v", chosen)
	}
}

func TestDropdownMenuItemLook(t *testing.T) {
	tk := theme.Light()
	open := ui.NewSignal(true)
	var chosen []string
	tt := menuTester(t, open, &chosen)
	tt.Advance(time.Second)
	rename, _ := tt.Find("Rename")
	duplicate, _ := tt.Find("Duplicate")
	if rowPitch := duplicate.Y - rename.Y; rowPitch != 32 {
		t.Errorf("rows are %v DIPs apart, want 32", rowPitch)
	}
	tt.MoveTo(ui.Point{X: duplicate.X + duplicate.W/2, Y: duplicate.Y + duplicate.H/2})
	tt.Advance(time.Second)
	hovered := testkit.PixelAt(tt, 400, duplicate.X-6, duplicate.Y+duplicate.H/2)
	if want := testkit.Over(tk.BgElevated, tk.FillTertiary); !testkit.Near(hovered, want) {
		t.Errorf("hovered item = %+v, want FillTertiary over BgElevated %+v", hovered, want)
	}
	if rest := testkit.PixelAt(tt, 400, rename.X-6, rename.Y+rename.H/2); !testkit.Near(rest, tk.BgElevated) {
		t.Errorf("resting item = %+v, want BgElevated %+v", rest, tk.BgElevated)
	}
	share, _ := tt.Find("Share")
	del, _ := tt.Find("Delete")
	if gap := del.Y - share.Y; gap != 32+9 {
		t.Errorf("Delete is %v DIPs below Share, want a row plus the 9 DIP divider", gap)
	}
}

func TestDropdownMenuPreservesKeyboardFocusAcrossItemsSourceUpdate(t *testing.T) {
	open := ui.NewSignal(false)
	label := ui.NewSignal("Rename")
	var chosen []string
	tt := testkit.NewTester(t, testkit.Centered(func() {
		DropdownMenu(open, DropdownMenuProps{
			ItemsSource: func() []MenuItem {
				return []MenuItem{
					{Key: "rename", Label: label.Get()},
					{Key: "delete", Label: "Delete"},
				}
			},
			OnChoose: func(key string) { chosen = append(chosen, key) },
		}, func(tr ui.Element) {
			tr.Style(s.Padding(6, 12)).Children(func() { ui.Text("Actions") })
		})
	}), 400, 400)

	tt.Key(0, ui.KeyTab)
	tt.Key(0, ui.KeyEnter)
	tt.Advance(time.Second)
	if !open.Peek() || !tt.HasText("Rename") {
		t.Fatalf("menu did not open via keyboard: open=%v texts=%q", open.Peek(), tt.Texts())
	}
	label.Set("Renommer")
	tt.Frame()
	if !tt.HasText("Renommer") {
		t.Fatalf("label did not update: texts=%q", tt.Texts())
	}
	tt.Key(0, ui.KeyEnter)
	tt.Advance(time.Second)
	if len(chosen) != 1 || chosen[0] != "rename" {
		t.Fatalf("chosen = %v, want [rename]", chosen)
	}
}

func TestDropdownMenuRightToLeftMirrorsItsRows(t *testing.T) {
	open := ui.NewSignal(true)
	var chosen []string
	tt := menuTester(t, open, &chosen)
	tt.SetDirection(ui.RightToLeft)
	tt.Advance(time.Second)
	rename, ok := tt.AccessByRole(ui.RoleMenuItem, "Rename F2")
	if !ok {
		t.Fatalf("no Rename row in %q", tt.Texts())
	}
	key, ok := tt.Find("F2")
	if !ok {
		t.Fatal("no F2 hotkey")
	}
	// The cap hangs 7 DIPs over the row's end, the left right to left, with 8 DIPs of its own
	// padding before the text.
	if want := rename.Bounds.X + 12 - 7 + 8; key.X < want-1.5 || key.X > want+1.5 {
		t.Errorf("hotkey F2 at x %v, want %v at the row's end", key.X, want)
	}
	dup, ok := tt.AccessByRole(ui.RoleMenuItem, "Duplicate x2")
	if !ok {
		t.Fatal("no Duplicate row")
	}
	extra, ok := tt.Find("x2")
	if !ok || extra.X < dup.Bounds.X+12-0.5 || extra.X > dup.Bounds.X+12+0.5 {
		t.Errorf("extra at %+v (shown %v), want flush with the row's end %v", extra, ok, dup.Bounds.X+12)
	}
}

func TestDropdownMenuTruncatedLabelDoesNotInterceptEscape(t *testing.T) {
	longLabel := "Extremely Long Dropdown Menu Action Label That Overflows Narrow Panel"
	open := ui.NewSignal(true)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			DropdownMenu(open, DropdownMenuProps{
				Items: []MenuItem{{Key: "long", Label: longLabel}},
			}, func(tr ui.Element) {
				tr.Style(s.Padding(6, 12)).Children(func() { ui.Text("Menu") })
			})
		})
	}), 160, 200)
	tt.Advance(time.Second)
	r, ok := tt.Find(longLabel)
	if !ok {
		t.Fatalf("longLabel not found; texts %q", tt.Texts())
	}
	tt.MoveTo(r.Center())
	tt.Advance(time.Second)
	tt.Frame()
	if _, ok := tt.AccessByRole(ui.RoleTooltip, ""); ok {
		t.Errorf("unexpected tooltip on clipped dropdown item; access=%+v", tt.AccessAll())
	}
	tt.Key(0, ui.KeyEscape)
	tt.Advance(time.Second)
	tt.Frame()
	if open.Peek() {
		t.Fatalf("single Escape while hovering clipped dropdown item did not close menu; texts=%q", tt.Texts())
	}
	if tt.HasText(longLabel) {
		t.Fatalf("dropdown item still visible after single Escape; texts=%q", tt.Texts())
	}
}
