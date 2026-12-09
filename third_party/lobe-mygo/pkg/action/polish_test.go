package action

import (
	"strings"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/overlay"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func TestButtonDisabledCursorAndTruncationTooltip(t *testing.T) {
	t.Run("disabled cursor", func(t *testing.T) {
		disabled := ui.NewSignal(true)
		tt := testkit.NewTester(t, testkit.Centered(func() {
			Button("Save", ButtonProps{}).Disabled(disabled)
		}), 300, 100)
		info, ok := tt.AccessByRole(ui.RoleButton, "Save")
		if !ok {
			t.Fatal("no Save button")
		}
		mid := ui.Point{X: info.Bounds.X + info.Bounds.W/2, Y: info.Bounds.Y + info.Bounds.H/2}
		tt.MoveTo(mid)
		if got := tt.Cursor(); got != s.CursorNotAllowed {
			t.Errorf("disabled button cursor = %v, want CursorNotAllowed", got)
		}
		disabled.Set(false)
		tt.Frame()
		tt.MoveTo(ui.Point{X: 0, Y: 0})
		tt.MoveTo(mid)
		if got := tt.Cursor(); got != s.CursorPointer {
			t.Errorf("enabled button cursor = %v, want CursorPointer", got)
		}
	})

	t.Run("truncation tooltip", func(t *testing.T) {
		long := "A very long button label that must truncate in narrow containers"
		tt := testkit.NewTester(t, testkit.Centered(func() {
			ui.Box().Style(s.Width(90)).Children(func() {
				Button(long, ButtonProps{}).Style(s.MaxWidth(90))
			})
		}), 400, 140)
		info, ok := tt.AccessByRole(ui.RoleButton, long)
		if !ok {
			t.Fatal("no button")
		}
		tt.MoveTo(ui.Point{X: info.Bounds.X + info.Bounds.W/2, Y: info.Bounds.Y + info.Bounds.H/2})
		tt.Advance(time.Second)
		tt.Frame()
		if n := strings.Count(strings.Join(tt.Texts(), "\n"), long); n != 2 {
			t.Errorf("truncated button text count = %d, want 2 (label + tip): %q", n, tt.Texts())
		}
	})
}

func TestActionIconDisabledCursor(t *testing.T) {
	disabled := ui.NewSignal(true)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ActionIcon(lucide.Copy(), ActionIconProps{Title: "Copy"}).Disabled(disabled)
	}), 200, 100)
	info, ok := tt.AccessByRole(ui.RoleButton, "Copy")
	if !ok {
		t.Fatal("no Copy ActionIcon")
	}
	mid := ui.Point{X: info.Bounds.X + info.Bounds.W/2, Y: info.Bounds.Y + info.Bounds.H/2}
	tt.MoveTo(mid)
	if got := tt.Cursor(); got != s.CursorNotAllowed {
		t.Errorf("disabled ActionIcon cursor = %v, want CursorNotAllowed", got)
	}
}

func TestSegmentedDisabledCursorAndBlockTruncation(t *testing.T) {
	t.Run("disabled cursor", func(t *testing.T) {
		sel := ui.NewSignal(0)
		tt := testkit.NewTester(t, testkit.Centered(func() {
			Segmented(sel, []string{"Alpha", "Beta"}, SegmentedProps{}).Disabled(true)
		}), 300, 100)
		r, ok := tt.Find("Alpha")
		if !ok {
			t.Fatal("no Alpha segment")
		}
		tt.MoveTo(ui.Point{X: r.X + r.W/2, Y: r.Y + r.H/2})
		if got := tt.Cursor(); got != s.CursorNotAllowed {
			t.Errorf("disabled segment cursor = %v, want CursorNotAllowed", got)
		}
	})

	t.Run("block clips and shows truncation tooltip", func(t *testing.T) {
		sel := ui.NewSignal(0)
		first := "Very long first segment option name"
		second := "Very long second segment option name"
		tt := testkit.NewTester(t, testkit.Centered(func() {
			ui.Box().Style(s.Width(140)).Children(func() {
				Segmented(sel, []string{first, second}, SegmentedProps{Block: true})
			})
		}), 400, 160)
		r1, ok1 := tt.Find(first)
		r2, ok2 := tt.Find(second)
		if !ok1 || !ok2 {
			t.Fatal("missing segments")
		}
		if r1.W > 75 || r2.W > 75 {
			t.Errorf("block segments overflowed: r1=%+v r2=%+v, want <= 75 DIP each inside 140 DIP container", r1, r2)
		}
		tt.MoveTo(ui.Point{X: r1.X + r1.W/2, Y: r1.Y + r1.H/2})
		tt.Advance(time.Second)
		tt.Frame()
		if n := strings.Count(strings.Join(tt.Texts(), "\n"), first); n != 2 {
			t.Errorf("truncated block segment text count = %d, want 2 (label + tip): %q", n, tt.Texts())
		}
	})
}

func TestActionGroupDisabledNoDoubleDimAndNoBorderlessHover(t *testing.T) {
	tk := theme.Light()

	// Disabled GroupBorderless must not show hover background and must show CursorNotAllowed.
	tt, _ := groupTester(t, ActionGroupProps{
		Size:     theme.Small,
		Variant:  GroupBorderless,
		Disabled: true,
	})
	copyB, ok := tt.AccessByRole(ui.RoleButton, "Copy")
	if !ok {
		t.Fatal("no Copy icon")
	}
	tt.MoveTo(ui.Point{X: copyB.Bounds.X + 12, Y: copyB.Bounds.Y + 12})
	tt.Advance(300 * time.Millisecond)
	tt.Frame()
	if got := tt.Cursor(); got != s.CursorNotAllowed {
		t.Errorf("disabled ActionGroup cursor = %v, want CursorNotAllowed", got)
	}
	if px := testkit.PixelAt(tt, 400, copyB.Bounds.X-1, copyB.Bounds.Y+12); !testkit.Near(px, tk.BgLayout) {
		t.Errorf("disabled borderless group hovered padding = %+v, want BgLayout %+v", px, tk.BgLayout)
	}

	// Disabled ActionGroup with GroupOutlined must dim once (0.5x), not 0.25x on its children:
	// compare a single disabled ActionIcon (0.5x) against an icon inside a disabled ActionGroup.
	singleTT := testkit.NewTester(t, testkit.Centered(func() {
		ActionIcon(lucide.Copy(), ActionIconProps{
			Size:    theme.Small,
			Variant: ActionIconFilled,
			Title:   "Copy",
		}).Disabled(true)
	}), 200, 100)
	singleInfo, _ := singleTT.AccessByRole(ui.RoleButton, "Copy")
	singleBg := testkit.PixelAt(singleTT, 200, singleInfo.Bounds.X+2, singleInfo.Bounds.Y+2)

	groupTT := testkit.NewTester(t, testkit.Centered(func() {
		ActionGroup(ActionGroupProps{
			Size:     theme.Small,
			Variant:  GroupBorderless,
			Disabled: true,
			Items:    []ActionGroupItem{{Key: "copy", Icon: lucide.Copy(), Label: "Copy"}},
		})
	}), 200, 100)
	groupInfo, _ := groupTT.AccessByRole(ui.RoleButton, "Copy")
	// Verify the glyph ink inside the disabled group is not double-dimmed (stays near single-dimmed opacity).
	singleInk := testkit.Ink(singleTT, 200, singleInfo.Bounds, singleBg)
	groupInk := testkit.Ink(groupTT, 200, groupInfo.Bounds, tk.BgLayout)
	if !testkit.Near(groupInk, singleInk) {
		t.Errorf("disabled ActionGroup child ink %+v differs from single-disabled ActionIcon %+v (double-dimmed?)", groupInk, singleInk)
	}
}

func TestActionGroupMoreLabelReactsToLocaleWithoutRemount(t *testing.T) {
	mounts := 0
	tt := testkit.NewTester(t, testkit.Centered(func() {
		mounts++
		ActionGroup(ActionGroupProps{
			Size:  theme.Small,
			Items: []ActionGroupItem{{Key: "copy", Icon: lucide.Copy(), Label: "Copy"}},
			Menu:  []overlay.MenuItem{{Key: "share", Label: "Share"}},
		})
	}), 300, 100)
	if _, ok := tt.AccessByRole(ui.RoleMenuButton, "More"); !ok {
		t.Fatal("missing More button in en")
	}
	tt.SetLocale("zh-Hans")
	tt.Frame()
	if mounts != 1 {
		t.Errorf("mounts = %d after SetLocale, want 1 (in-place update)", mounts)
	}
	if _, ok := tt.AccessByRole(ui.RoleMenuButton, "更多"); !ok {
		t.Error("More button did not update to 更多 on locale switch")
	}
}

func TestCopyButtonShowsCopiedTooltipWhileHoveredAndReactsToLocale(t *testing.T) {
	mounts := 0
	tt := testkit.NewTester(t, testkit.Centered(func() {
		mounts++
		CopyButton("hello", CopyButtonProps{})
	}), 300, 140)
	info, ok := tt.AccessByRole(ui.RoleButton, "Copy")
	if !ok {
		t.Fatal("no Copy button")
	}
	mid := ui.Point{X: info.Bounds.X + info.Bounds.W/2, Y: info.Bounds.Y + info.Bounds.H/2}
	// Hover CopyButton, then click without moving the pointer away.
	tt.MoveTo(mid)
	tt.Advance(700 * time.Millisecond)
	tt.Frame()
	if !tt.HasText("Copy") {
		t.Fatal("hover tooltip Copy did not appear before click")
	}
	tt.ClickAt(mid)
	tt.Advance(150 * time.Millisecond)
	tt.Frame()
	if !tt.HasText("Copied") {
		t.Fatal("Copied confirmation tooltip did not appear after clicking hovered CopyButton")
	}
	if _, ok := tt.AccessByRole(ui.RoleTooltip, ""); !ok {
		t.Error("no RoleTooltip overlay after click")
	}
	// Switch locale while copied confirmation is visible: must update in place without remounting.
	tt.SetLocale("zh-Hans")
	tt.Frame()
	if mounts != 1 {
		t.Errorf("mounts = %d after SetLocale, want 1", mounts)
	}
	if !tt.HasText("已复制") {
		t.Error("Copied confirmation did not switch to 已复制 on locale change")
	}
	// After 2 seconds the confirmation dismisses cleanly.
	tt.Advance(2100 * time.Millisecond)
	tt.Frame()
	if tt.HasText("已复制") {
		t.Error("已复制 confirmation still visible after 2s")
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "复制"); !ok {
		t.Error("button label did not return to 复制 after 2s")
	}
}

func TestButtonAndBlockSegmentedTruncateInsideNarrowHorizontalRow(t *testing.T) {
	longBtn := "Very Long Action Button Label That Overflows Narrow Row"
	longA := "Extremely Long First Segmented Option Label"
	longB := "Extremely Long Second Segmented Option Label"

	t.Run("button_in_row", func(t *testing.T) {
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			ui.Row().Style(s.Width(140)).Children(func() {
				Button(longBtn, ButtonProps{})
			})
		}, 400, 120)
		info, ok := tt.AccessByRole(ui.RoleButton, longBtn)
		if !ok {
			t.Fatal("missing button")
		}
		if info.Bounds.W > 140.5 {
			t.Fatalf("button width in 140-DIP row = %.1f, want <= 140", info.Bounds.W)
		}
		tt.MoveTo(info.Bounds.Center())
		tt.Advance(time.Second)
		tt.Frame()
		if n := strings.Count(strings.Join(tt.Texts(), "\n"), longBtn); n != 2 {
			t.Errorf("truncated button in narrow row text count = %d, want 2 (label + tip): %q", n, tt.Texts())
		}
	})

	t.Run("block_segmented_in_row", func(t *testing.T) {
		sel := ui.NewSignal(0)
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			ui.Row().Style(s.Width(140)).Children(func() {
				Segmented(sel, []string{longA, longB}, SegmentedProps{Block: true})
			})
		}, 400, 120)
		aInfo, ok := tt.AccessByRole(ui.RoleRadio, longA)
		if !ok {
			t.Fatal("missing first segment")
		}
		bInfo, ok := tt.AccessByRole(ui.RoleRadio, longB)
		if !ok {
			t.Fatal("missing second segment")
		}
		if bInfo.Bounds.X+bInfo.Bounds.W > 140.5 {
			t.Fatalf("block segmented right edge in 140-DIP row = %.1f, want <= 140", bInfo.Bounds.X+bInfo.Bounds.W)
		}
		tt.MoveTo(aInfo.Bounds.Center())
		tt.Advance(time.Second)
		tt.Frame()
		if n := strings.Count(strings.Join(tt.Texts(), "\n"), longA); n != 2 {
			t.Errorf("truncated block segment in narrow row text count = %d, want 2 (label + tip): %q", n, tt.Texts())
		}
	})
}

func TestButtonKeepsIntrinsicWidthBesideFlexibleSibling(t *testing.T) {
	const label = "Save changes"
	// Measure the button's unconstrained intrinsic width under the active OS font
	// (e.g. SF Pro on macOS vs Segoe UI on Windows) so the test verifies zero
	// shrinking beside a flexible sibling without hardcoding macOS metrics.
	refTT := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Row().Children(func() {
			Button(label, ButtonProps{})
		})
	}, 400, 120)
	refTT.Frame()
	refBtn, ok := refTT.AccessByRole(ui.RoleButton, label)
	if !ok {
		t.Fatal("missing standalone Save changes button")
	}
	if refBtn.Bounds.W < 95 {
		t.Fatalf("standalone Save changes button width = %.2f DIP, want >= 95 DIP", refBtn.Bounds.W)
	}

	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Row().Style(s.Width(240), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Text("Long flexible page heading").Style(s.Grow(1), s.MinWidth(0), s.SingleLine(true))
			Button(label, ButtonProps{})
		})
	}, 400, 120)
	tt.Frame()

	btn, ok := tt.AccessByRole(ui.RoleButton, label)
	if !ok {
		t.Fatal("missing Save changes button")
	}
	if btn.Bounds.W < refBtn.Bounds.W-0.5 {
		t.Fatalf("Save changes button width = %.2f DIP, want full intrinsic width >= %.2f DIP", btn.Bounds.W, refBtn.Bounds.W-0.5)
	}
	t.Logf("Save changes button width in 240-DIP row = %.2f DIP (intrinsic %.2f DIP)", btn.Bounds.W, refBtn.Bounds.W)

	tt.MoveTo(btn.Bounds.Center())
	tt.Advance(time.Second)
	tt.Frame()
	if n := strings.Count(strings.Join(tt.Texts(), "\n"), label); n != 1 {
		t.Errorf("non-truncated Save changes button hover text count = %d, want 1 (no truncation tooltip): %q", n, tt.Texts())
	}
}
