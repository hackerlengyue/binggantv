package action

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/overlay"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func groupTester(t *testing.T, p ActionGroupProps) (*ui.Tester, *[]string) {
	t.Helper()
	got := new([]string)
	p.Items = []ActionGroupItem{
		{Key: "copy", Icon: lucide.Copy(), Label: "Copy"},
		{Key: "edit", Icon: lucide.Pencil(), Label: "Edit"},
		{Key: "delete", Icon: lucide.Trash(), Label: "Delete", Danger: true},
	}
	p.Menu = []overlay.MenuItem{{Key: "share", Label: "Share"}, {Key: "export", Label: "Export"}}
	p.OnChoose = func(key string) { *got = append(*got, key) }
	return testkit.NewTester(t, testkit.Centered(func() { ActionGroup(p) }), 400, 300), got
}

func TestActionGroupItemsAndMenu(t *testing.T) {
	tt, got := groupTester(t, ActionGroupProps{Size: theme.Small})
	copyB, ok := tt.AccessByRole(ui.RoleButton, "Copy")
	edit, _ := tt.AccessByRole(ui.RoleButton, "Edit")
	if !ok || copyB.Bounds.W != 24 || edit.Bounds.X != copyB.Bounds.X+24 || edit.Bounds.Y != copyB.Bounds.Y {
		t.Fatalf("copy %v edit %v: want 24 DIP icons side by side", copyB.Bounds, edit.Bounds)
	}
	if err := tt.Click("Edit"); err != nil {
		t.Fatal(err)
	}
	more, ok := tt.AccessByRole(ui.RoleMenuButton, "More")
	if !ok {
		t.Fatal("no More button for the menu")
	}
	tt.ClickAt(ui.Point{X: more.Bounds.X + 12, Y: more.Bounds.Y + 12})
	tt.Advance(time.Second)
	if err := tt.Click("Export"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	if len(*got) != 2 || (*got)[0] != "edit" || (*got)[1] != "export" {
		t.Errorf("got %q, want [edit export]", *got)
	}
}

func TestActionGroupSurfaceAndVertical(t *testing.T) {
	tk := theme.Light()
	tt, got := groupTester(t, ActionGroupProps{Size: theme.Small})
	copyB, _ := tt.AccessByRole(ui.RoleButton, "Copy")
	if px := testkit.PixelAt(tt, 400, copyB.Bounds.X-1, copyB.Bounds.Y+12); !testkit.Near(px, testkit.Over(tk.BgLayout, tk.FillTertiary)) {
		t.Errorf("group padding %+v, want the filled surface", px)
	}
	tt, got = groupTester(t, ActionGroupProps{Size: theme.Small, Vertical: true, Disabled: true})
	copyB, _ = tt.AccessByRole(ui.RoleButton, "Copy")
	edit, _ := tt.AccessByRole(ui.RoleButton, "Edit")
	if edit.Bounds.Y != copyB.Bounds.Y+24 || edit.Bounds.X != copyB.Bounds.X {
		t.Errorf("vertical: copy %v edit %v", copyB.Bounds, edit.Bounds)
	}
	tt.ClickAt(ui.Point{X: edit.Bounds.X + 12, Y: edit.Bounds.Y + 12})
	tt.Frame()
	if len(*got) != 0 {
		t.Errorf("a disabled group chose %q", *got)
	}
}

func TestActionGroupBorderlessAndShadowSurfaces(t *testing.T) {
	tk := theme.Light()
	tt, _ := groupTester(t, ActionGroupProps{Size: theme.Small, Variant: GroupBorderless})
	copyB, _ := tt.AccessByRole(ui.RoleButton, "Copy")
	if px := testkit.PixelAt(tt, 400, copyB.Bounds.X-1, copyB.Bounds.Y+12); !testkit.Near(px, tk.BgLayout) {
		t.Errorf("borderless group padding = %+v, want BgLayout %+v", px, tk.BgLayout)
	}
	tt, _ = groupTester(t, ActionGroupProps{Size: theme.Small, Variant: GroupOutlined, Shadow: true})
	copyB, _ = tt.AccessByRole(ui.RoleButton, "Copy")
	if px := testkit.PixelAt(tt, 400, copyB.Bounds.X-1, copyB.Bounds.Y+12); !testkit.Near(px, tk.BgContainer) {
		t.Errorf("outlined group padding = %+v, want BgContainer %+v", px, tk.BgContainer)
	}
}

func TestActionGroupKeepsItsFormerName(t *testing.T) {
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ActionIconGroup(ActionIconGroupProps{Items: []ActionGroupItem{{Key: "copy", Icon: lucide.Copy(), Label: "Copy"}}})
	}), 200, 200)
	if _, ok := tt.AccessByRole(ui.RoleButton, "Copy"); !ok {
		t.Error("ActionIconGroup no longer shows its items")
	}
}
