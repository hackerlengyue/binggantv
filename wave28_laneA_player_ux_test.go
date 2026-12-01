package main

import (
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
)

func TestWave28LaneALocalFileOrigin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "local video.mp4")
	remote := &model.Config{
		ID:   "remote",
		Type: model.ConfigTypeRemote,
		Channels: []model.Channel{
			{model.KeyName: "Remote", model.KeyURL: "https://example.test/live"},
		},
	}
	check := func(t *testing.T, ch model.Channel) {
		t.Helper()
		a := &app{
			configs:      []*model.Config{remote},
			favorites:    []model.Favorite{{Channel: remote.Channels[0]}},
			recentPlayed: []model.RecentlyPlay{{Key: ch.Key(), Channel: ch.Clone()}},
		}
		a.settings.language = "Deutsch"
		for _, ctx := range []localFileLaunchContext{
			localFileLaunchBuiltIn, localFileLaunchExplicitExternal, localFileLaunchDefaultExternal,
		} {
			if !a.allowsLocalFileOrigin("", nil, ch, ch.URL(), false, "", ctx, false) {
				t.Errorf("launch context %v rejected local video group %q", ctx, ch.Group())
			}
		}
	}

	for _, lang := range i18n.SupportedLanguages() {
		t.Run(string(lang.Code), func(t *testing.T) {
			ch, _, ok := buildDroppedLocalVideoChannel(path, lang.SettingValue)
			if !ok {
				t.Fatal("could not build a dropped local video")
			}
			check(t, ch)
		})
	}
	for _, group := range []string{"Local Video", "ローカル動画", "로컬 동영상", "本地視頻"} {
		t.Run(group, func(t *testing.T) {
			ch := model.Channel{
				model.KeyName:       "local video",
				model.KeyURL:        filePathToURL(path),
				model.KeyGroupTitle: " " + group + " ",
			}
			ch.EnsureKey()
			check(t, ch)
		})
	}
}

func TestWave28LaneALocalFileOriginPreservesProvenanceChecks(t *testing.T) {
	ch, _, ok := buildDroppedLocalVideoChannel(filepath.Join(t.TempDir(), "video.mp4"), "日本語")
	if !ok {
		t.Fatal("could not build a dropped local video")
	}
	tests := []struct {
		name   string
		change func(*app, model.Channel)
	}{
		{"matching remote config", func(a *app, ch model.Channel) {
			a.configs[0].Channels = []model.Channel{ch.Clone()}
		}},
		{"remote provenance", func(_ *app, ch model.Channel) {
			ch[model.KeyXtreamServer] = "https://example.test"
		}},
		{"snapshot provenance", func(_ *app, ch model.Channel) {
			ch[model.KeyEntryID] = "remote-entry"
		}},
		{"remote recent playback", func(a *app, _ model.Channel) {
			a.recentPlayed[0].ConfigID = "remote"
		}},
		{"favorite snapshot", func(a *app, ch model.Channel) {
			a.favorites = []model.Favorite{{Key: ch.Key(), Channel: ch.Clone()}}
		}},
		{"alternate routes", func(_ *app, ch model.Channel) {
			ch.SetSubChannels([]model.Channel{{model.KeyURL: ch.URL() + ".alternate"}})
		}},
		{"unrecognized group", func(_ *app, ch model.Channel) {
			ch[model.KeyGroupTitle] = "Local Video Archive"
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ch := ch.Clone()
			a := &app{
				configs:      []*model.Config{{ID: "remote", Type: model.ConfigTypeRemote}},
				recentPlayed: []model.RecentlyPlay{{Key: ch.Key(), Channel: ch.Clone()}},
			}
			tc.change(a, ch)
			for _, ctx := range []localFileLaunchContext{
				localFileLaunchBuiltIn, localFileLaunchExplicitExternal, localFileLaunchDefaultExternal, localFileLaunchSplit,
			} {
				if a.allowsLocalFileOrigin("", nil, ch, ch.URL(), false, "", ctx, false) {
					t.Errorf("launch context %v authorized a file from %s", ctx, tc.name)
				}
			}
		})
	}
}

func TestWave28LaneALocalFileOriginOnlyAppliesToSelectedFile(t *testing.T) {
	dir := t.TempDir()
	ch, _, ok := buildDroppedLocalVideoChannel(filepath.Join(dir, "video.mp4"), "English")
	if !ok {
		t.Fatal("could not build a dropped local video")
	}
	a := &app{configs: []*model.Config{{ID: "remote", Type: model.ConfigTypeRemote}}}
	otherURL := filePathToURL(filepath.Join(dir, "other.mp4"))
	if a.allowsLocalFileOrigin("", nil, ch, otherURL, false, "", localFileLaunchExplicitExternal, false) {
		t.Fatal("local video group authorized a different file")
	}
}

type wave28LaneACaptionWindow struct {
	minimized bool
	maximized bool
	closed    bool
}

func (w *wave28LaneACaptionWindow) Minimize()         { w.minimized = true }
func (w *wave28LaneACaptionWindow) IsMaximized() bool { return w.maximized }
func (w *wave28LaneACaptionWindow) ToggleMaximize()   { w.maximized = !w.maximized }
func (w *wave28LaneACaptionWindow) Close()            { w.closed = true }

func TestWave28LaneAPlayerCaptionButtonsInMiniMode(t *testing.T) {
	win := &wave28LaneACaptionWindow{}
	buttons := []string{"minimize", "maximize", "close"}
	tr := i18n.Translator("简体中文")
	miniMode := false
	view := ui.NewTester(func(c *ui.Context) {
		ui.Row(c).Children(func() { playerCaptionButtons(c, buttons, win, miniMode, tr) })
	}, 200, 60)

	check := func(wantMaximize bool) {
		t.Helper()
		for _, label := range []string{"最小化", "关闭窗口"} {
			if _, ok := view.AccessByRole(ui.RoleButton, label); !ok {
				t.Errorf("caption button %q missing with Mini mode = %t", label, miniMode)
			}
		}
		if _, ok := view.AccessByRole(ui.RoleButton, "最大化"); ok != wantMaximize {
			t.Errorf("Maximize visible = %t with Mini mode = %t, want %t", ok, miniMode, wantMaximize)
		}
	}

	check(true)
	if err := view.Click("最大化"); err != nil {
		t.Fatal(err)
	}
	if !win.maximized {
		t.Fatal("Maximize did not maximize the full player")
	}
	if err := view.Click("还原窗口"); err != nil {
		t.Fatal(err)
	}
	if win.maximized {
		t.Fatal("Restore did not unmaximize the full player")
	}

	miniMode = true
	view.Frame()
	check(false)
	if err := view.Click("最小化"); err != nil {
		t.Fatal(err)
	}
	if err := view.Click("关闭窗口"); err != nil {
		t.Fatal(err)
	}
	if !win.minimized || !win.closed {
		t.Fatal("Minimize and Close should remain functional in Mini mode")
	}

	miniMode = false
	view.Frame()
	check(true)
}

func TestWave28LaneAPlayerEscapeRepeat(t *testing.T) {
	a := &app{}
	t.Cleanup(a.clearPlayerExtra)
	a.player.fullScreen = true
	a.player.drawerOpen = true
	a.openFusionCalibration()
	ex := a.playerExtra()
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)

	view.KeyDown(ui.KeyEscape)
	if ex.fusionCalOpen || !a.player.drawerOpen || !a.player.fullScreen {
		t.Fatal("first Escape should dismiss only FusionSync calibration")
	}
	for range 3 {
		view.KeyRepeat(0, ui.KeyEscape)
	}
	view.KeyUp(ui.KeyEscape)
	if !a.player.drawerOpen || !a.player.fullScreen {
		t.Fatal("holding Escape after calibration should leave the drawer and fullscreen active")
	}

	view.KeyDown(ui.KeyEscape)
	if a.player.drawerOpen || !a.player.fullScreen {
		t.Fatal("second Escape should dismiss only the drawer")
	}
	view.KeyRepeat(0, ui.KeyEscape)
	view.KeyUp(ui.KeyEscape)
	if !a.player.fullScreen {
		t.Fatal("holding Escape after dismissing the drawer exited fullscreen")
	}

	view.Key(0, ui.KeyEscape)
	if a.player.fullScreen {
		t.Fatal("fresh Escape with all overlays dismissed should exit fullscreen")
	}
}

func TestWave28LaneACompanionEscapeRepeat(t *testing.T) {
	a := &app{}
	closes := 0
	a.setWindowHooks(windowHooks{closePlayerCompanions: func() { closes++ }})
	view := ui.NewTester(a.playerInfoWindowView, 480, 360)

	view.KeyRepeat(0, ui.KeyEscape)
	if closes != 0 {
		t.Fatalf("repeated Escape requested %d companion closes, want 0", closes)
	}
	view.KeyDown(ui.KeyEscape)
	view.KeyRepeat(0, ui.KeyEscape)
	view.KeyUp(ui.KeyEscape)
	if closes != 1 {
		t.Fatalf("fresh Escape and repeat requested %d companion closes, want 1", closes)
	}
}

func TestWave28LaneAPlayerTopBarLocalizesMissingChannel(t *testing.T) {
	a := &app{}
	t.Cleanup(a.clearPlayerExtra)
	a.settings.language = "English"
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	bar := ui.TitleBar{Height: 44}
	view.SetTitleBar(bar)

	for _, element := range view.AccessAll() {
		bounds := element.Bounds
		if element.Name == "No channel selected" && bounds.Y >= 0 && bounds.Y+bounds.H <= bar.Height {
			return
		}
	}
	t.Fatalf("missing English title in the player top bar, texts = %q", view.Texts())
}
