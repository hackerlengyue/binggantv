package main

import (
	"testing"

	"github.com/egoist/mygo/ui"
)

const (
	playerWindowSizeTitle    = "按视频比例调整窗口"
	playerWindowSizeSubtitle = "关闭时保持默认或上次窗口大小不变，开启后切换频道按视频比例调整高度"
)

// newPlayerWindowSizeTestApp opens the Video settings page with a non-default
// aspect ratio, so a toggle that wrongly rewrote defaultAspect is detectable.
func newPlayerWindowSizeTestApp(t *testing.T) (*app, *ui.Tester) {
	t.Helper()
	a := newApp()
	a.settings.language = "简体中文"
	a.settingsCategoryID = "video"
	a.settings.defaultAspect = "16:9"
	a.settings.autoFitPlayerWindow = false
	// A4 lands settingsWindowView() with no arguments; until then the legacy
	// context-taking signature is bridged here.
	tt := newUITester(t, func() { a.settingsWindowView(ui.Current()) }, 820, 900)
	tt.Frame()
	return a, tt
}

func playerWindowSizeSwitch(t *testing.T, tt *ui.Tester) ui.AccessInfo {
	t.Helper()
	info, ok := tt.AccessByRole(ui.RoleSwitch, playerWindowSizeTitle)
	if !ok {
		t.Fatalf("video settings has no %q switch; access=%v", playerWindowSizeTitle, tt.AccessAll())
	}
	return info
}

// TestPlayerWindowSizeControlRendering pins the new Video -> Player settings row.
func TestPlayerWindowSizeControlRendering(t *testing.T) {
	_, tt := newPlayerWindowSizeTestApp(t)
	if !tt.HasText(playerWindowSizeTitle) || !tt.HasText(playerWindowSizeSubtitle) {
		t.Fatalf("window-size toggle row missing from Video settings; texts=%q", tt.Texts())
	}
	if info := playerWindowSizeSwitch(t, tt); info.Checked {
		t.Fatal("auto-fit switch starts on, want off until the user opts in")
	}
}

// TestPlayerWindowSizeControlPointerToggle clicks the real switch and checks the
// bound field changes without touching the picture-aspect preference.
func TestPlayerWindowSizeControlPointerToggle(t *testing.T) {
	a, tt := newPlayerWindowSizeTestApp(t)
	info := playerWindowSizeSwitch(t, tt)
	tt.ClickAt(ui.Point{info.Bounds.X + info.Bounds.W/2, info.Bounds.Y + info.Bounds.H/2})
	tt.Frame()
	if !a.settings.autoFitPlayerWindow {
		t.Fatal("pointer click on the switch did not enable autoFitPlayerWindow")
	}
	if a.settings.defaultAspect != "16:9" {
		t.Fatalf("pointer toggle rewrote defaultAspect to %q", a.settings.defaultAspect)
	}
}

// TestPlayerWindowSizeControlKeyboardToggle reaches the switch with Tab and
// toggles it with Space, matching the keyboard path of the sibling switches.
func TestPlayerWindowSizeControlKeyboardToggle(t *testing.T) {
	a, tt := newPlayerWindowSizeTestApp(t)
	focused := false
	for attempts := 0; attempts < 200 && !focused; attempts++ {
		tt.Key(0, ui.KeyTab)
		focused = tt.Focused(playerWindowSizeTitle)
	}
	if !focused {
		t.Fatalf("Tab never reached the window-size switch; texts=%q", tt.Texts())
	}
	tt.Key(0, ui.KeySpace)
	tt.Frame()
	if !a.settings.autoFitPlayerWindow {
		t.Fatal("Space on the focused switch did not enable autoFitPlayerWindow")
	}
	if a.settings.defaultAspect != "16:9" {
		t.Fatalf("keyboard toggle rewrote defaultAspect to %q", a.settings.defaultAspect)
	}
}
