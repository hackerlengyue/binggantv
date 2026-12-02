package main

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/epg"
	"binggantv/internal/model"
	"binggantv/internal/store"
	"binggantv/internal/subtitle"
)

func laneAPlayer(t *testing.T) (*app, *fakeNativePlayerSurface, *ui.Tester) {
	t.Helper()
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.settings.language = "简体中文"
	a.player.channel = model.Channel{model.KeyName: "Test VOD", model.KeyURL: "https://example.test/video",
		model.KeyFusionVideo: "https://example.test/video", model.KeyFusionAudio: "https://example.test/audio"}
	a.player.sessionActive, a.player.nativeActive, a.player.playing = true, true, true
	surf := newFakeNativePlayerSurface(backendKindLibmpv)
	a.player.nativeSurf = surf
	a.player.nativeSnap.State = "playing"
	a.player.nativeSnap.DurationSec = 300
	return a, surf, ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
}

func laneAClick(t *testing.T, view *ui.Tester, label string) {
	t.Helper()
	if err := view.Click(label); err != nil {
		t.Fatal(err)
	}
}

func TestAgyInteractionLaneASeekAndAdjustmentFocus(t *testing.T) {
	a, surf, view := laneAPlayer(t)
	laneAClick(t, view, "播放进度")
	before := surf.seekPos
	view.Key(0, ui.KeyRight)
	if surf.seekPos != before+10 || before <= 0 {
		t.Fatalf("scrub to %v followed by Right sought to %v", before, surf.seekPos)
	}

	// Start with keyboard focus in the channel filter. Entering either adjustment
	// mode must transfer it even when an embedded drawer stays visible behind it.
	a.player.drawerOpen, a.player.drawerTab = true, 3
	view.Frame()
	laneAClick(t, view, "筛选播放列表频道")
	a.openFusionCalibration()
	view.Frame()
	view.ClickAt(100, 170)
	view.RightClickAt(100, 170)
	if !a.player.drawerOpen || len(view.Menu()) != 0 {
		t.Fatalf("calibration backdrop leaked pointer input: drawer=%v menu=%v", a.player.drawerOpen, view.Menu())
	}
	laneAClick(t, view, "+100")
	view.Key(0, ui.KeyRight)
	ex := a.playerExtra()
	if ex.fusionCalDraftMs != 200 {
		t.Fatalf("calibration after click and Right = %d", ex.fusionCalDraftMs)
	}
	view.Key(0, ui.KeyEnter)
	if ex.fusionCalOpen || a.player.audioOffsetM != 200 {
		t.Fatalf("Enter did not save calibration: open=%t offset=%d error=%q", ex.fusionCalOpen, a.player.audioOffsetM, ex.fusionCalSaveErr)
	}

	a.player.drawerOpen = false
	view.Frame()
	laneAClick(t, view, "字幕设置")
	if err := view.ChooseMenuItem("字幕位置微调"); err != nil {
		t.Fatal(err)
	}
	x := ex.subAdjustDraftX
	laneAClick(t, view, "右移字幕")
	view.Key(0, ui.KeyLeft)
	if ex.subAdjustDraftX != x || surf.seekPos != before+10 {
		t.Fatalf("adjustment used playback input: x=%v seek=%v", ex.subAdjustDraftX, surf.seekPos)
	}
	view.Key(0, ui.KeyEnter)
	if ex.subAdjustMode || !a.settings.subFloating {
		t.Fatal("Enter did not commit subtitle adjustment")
	}

	a.player.playlist = []model.Channel{a.player.channel, {model.KeyName: "Next", model.KeyURL: "https://example.test/next"}}
	view.Frame()
	laneAClick(t, view, "播放进度")
	view.Key(0, ui.KeyDown)
	if a.player.playlistIdx != 1 {
		t.Fatal("Down after scrub did not switch channel")
	}
}

func TestAgyInteractionLaneADrawerButtonFocus(t *testing.T) {
	a, _, view := laneAPlayer(t)
	view.SetSize(1200, 1600)
	a.player.drawerOpen = true
	view.Frame()
	laneAClick(t, view, "+25")
	view.Key(0, ui.KeySpace)
	if a.player.playing || a.player.audioOffsetM != 25 {
		t.Fatalf("Space after delay click: playing=%v offset=%d", a.player.playing, a.player.audioOffsetM)
	}
	a.player.drawerTab = 1
	day := playerEPGDayFromKey(time.Now().Format(time.DateOnly))
	previous := day.AddDate(0, 0, -1)
	a.player.epgResult = &epg.LookupResult{UsedDIYP: true, Programs: []epg.Programme{
		{Title: "Yesterday", Start: previous, Stop: day}, {Title: "Today", Start: day, Stop: day.AddDate(0, 0, 1)},
	}}
	view.Frame()
	laneAClick(t, view, day.Format("02")+" 今日")
	view.Key(0, ui.KeySpace)
	if !a.player.playing {
		t.Fatal("Space after EPG day click did not resume playback")
	}

}

func TestAgyInteractionLaneAMenuInput(t *testing.T) {
	for _, gear := range []bool{true, false} {
		a, _, view := laneAPlayer(t)
		a.player.volume = .5
		if gear {
			laneAClick(t, view, "播放设置")
		} else {
			view.RightClickAt(250, 240)
		}
		if len(view.Menu()) == 0 {
			t.Fatal("menu did not open")
		}
		load := a.player.loadReqID
		for _, key := range []ui.Key{ui.KeyM, ui.KeyF, ui.KeyI, ui.KeyE, ui.KeyC, ui.KeyP, ui.KeyT, ui.KeyR, ui.KeyMinus, ui.KeyEqual, ui.KeyH} {
			view.Key(0, key)
			if len(view.Menu()) == 0 || a.player.muted || a.player.fullScreen || a.player.drawerOpen || a.player.miniMode || a.player.pinned || a.player.loadReqID != load || a.player.volume != .5 || a.player.controlsHidden {
				t.Fatalf("gear=%v key=%v leaked through menu", gear, key)
			}
		}
		view.Scroll(250, 240, 0, 120)
		if a.player.volume != .5 {
			t.Fatal("menu wheel changed volume")
		}
		view.Key(0, ui.KeyEscape)
		view.Key(0, ui.KeyM)
		if len(view.Menu()) != 0 || !a.player.muted {
			t.Fatal("shortcuts did not resume after menu dismissal")
		}
	}
}

func TestAgyInteractionLaneAMenuTypeAhead(t *testing.T) {
	a, _, view := laneAPlayer(t)
	a.settings.language = "en"
	view.Frame()
	view.RightClickAt(250, 240)
	view.TypeKey(0, ui.KeyM, "m")
	mute := a.trPlayer("静音")
	item, ok := view.AccessByRole(ui.RoleMenuItemCheckBox, mute)
	if a.player.muted || !ok || !item.Focused {
		t.Fatalf("M in canvas menu: muted=%t item=%+v menu=%v", a.player.muted, item, view.Menu())
	}
}

func TestAgyInteractionLaneAChromePointerAndManualHide(t *testing.T) {
	a, _, view := laneAPlayer(t)
	a.settings.showChannelInfo = true
	view.Frame()
	seek, ok := view.Find("播放进度")
	if !ok {
		t.Fatal("missing seek slider")
	}
	hud, ok := view.Find("下载")
	if !ok {
		t.Fatal("missing HUD telemetry")
	}
	// Click blank dock padding and the noninteractive HUD telemetry label.
	for _, point := range [][2]float32{{seek.X + 4, seek.Y + seek.H + 2}, {hud.X + hud.W/2, hud.Y + hud.H/2}} {
		view.ClickAt(point[0], point[1])
		view.ClickAt(point[0], point[1])
		view.RightClickAt(point[0], point[1])
		if a.player.fullScreen || len(view.Menu()) != 0 {
			t.Fatalf("chrome at %v reached canvas", point)
		}
	}
	mute, ok := view.Find("静音")
	if !ok {
		t.Fatal("missing volume button")
	}
	view.Move(mute.X+mute.W/2, mute.Y+mute.H/2)
	vol, ok := view.Find("音量")
	if !ok {
		t.Fatal("volume capsule did not appear")
	}
	view.ClickAt(vol.X+2, vol.Y+vol.H+2)
	if !a.player.volumePopoverOpen {
		t.Fatal("clicking capsule padding dismissed it")
	}
	view.Move(250, 240)
	view.Key(0, ui.KeyH)
	if !a.player.controlsHidden {
		t.Fatal("could not hide controls")
	}
	a.player.playing = false
	view.Frame()
	a.player.playing = true
	view.Frame()
	if a.player.controlsHidden || a.playerExtra().chrome.hidden {
		t.Fatal("pause left controls hidden on resume")
	}
	laneAClick(t, view, "播放设置")
	if err := view.ChooseMenuItem("隐藏控制栏 (H)"); err != nil {
		t.Fatal(err)
	}
	view.Advance(playerControlsFadeDuration + time.Millisecond)
	if !a.player.controlsHidden || !a.playerExtra().chrome.hidden {
		t.Fatalf("gear hide: manual=%t hidden=%t menu=%v gear=%t menuActive=%t vol=%t", a.player.controlsHidden, a.playerExtra().chrome.hidden, view.Menu(), a.playerExtra().gearMenuOpen, a.playerExtra().openMenuActive, a.player.volumePopoverOpen)
	}
	view.Key(0, ui.KeyH)
	view.ClickAt(250, 240)
	view.ClickAt(250, 240)
	if !a.player.fullScreen {
		t.Fatal("canvas no longer receives double clicks")
	}
}

func TestAgyInteractionLaneASubtitleTranslationMenu(t *testing.T) {
	a, _, view := laneAPlayer(t)
	a.settings.subTranslationMode = "仅译文"
	view.SetSize(1200, 1200)
	for _, tc := range []struct {
		mode  int
		pref  bool
		label string
	}{{3, false, "仅译文"}, {2, true, "关闭"}, {1, true, "仅译文"}, {0, false, "关闭"}} {
		a.player.subtitleMode = tc.mode
		a.settings.enableSubTranslation = tc.pref
		view.Frame()
		laneAClick(t, view, "字幕设置")
		want := "翻译模式" + localeColon(a.settings.language) + tc.label
		if !slices.Contains(view.Menu(), want) {
			t.Fatalf("mode=%d pref=%v missing %q in %v", tc.mode, tc.pref, want, view.Menu())
		}
		laneAClick(t, view, want)
		for _, label := range []string{"关闭", "双语", "仅译文"} {
			item, ok := view.AccessByRole(ui.RoleMenuItemCheckBox, label)
			if !ok || item.Checked != (label == tc.label) {
				t.Fatalf("mode=%d pref=%v %q checked=%v found=%v", tc.mode, tc.pref, label, item.Checked, ok)
			}
		}
		view.Key(0, ui.KeyEscape)
		view.Key(0, ui.KeyEscape)
	}
}

func TestAgyInteractionLaneASettingsNavigation(t *testing.T) {
	for _, tc := range []struct {
		category, sheet string
		open            func(*app)
	}{{"advanced", "proxy", (*app).openNewProxySheet}, {"epg", "", (*app).openPlayerEPGSettings}} {
		a := newTestAppWithStore(t)
		a.settingsSubSheet = "translator"
		a.subTestBusy = true
		a.resetConfirmOpen, a.backupReplaceConfirmOpen, a.asrDeleteConfirmOpen = true, true, true
		a.asrDeleteConfirmSpec = subtitle.ASRModelSpec{ID: "old"}
		a.asrDeleteConfirmName = "old"
		a.dangerConfirmKind = "homePod"
		a.updateLogModalOpen, a.faqModalOpen = true, true
		tc.open(a)
		if a.settingsCategoryID != tc.category || a.settingsSubSheet != tc.sheet || a.settingsConfirmationOpen() || a.asrDeleteConfirmName != "" || !reflect.DeepEqual(a.asrDeleteConfirmSpec, subtitle.ASRModelSpec{}) || a.updateLogModalOpen || a.faqModalOpen || a.subTestBusy {
			t.Fatalf("navigation to %s retained transient state", tc.category)
		}
		a.settingsCategoryID, a.settingsSubSheet, a.asrDownloadMsg, a.asrDownloading = "ai", "asr", "running", true
		tc.open(a)
		if a.settingsCategoryID != "ai" || a.settingsSubSheet != "asr" || a.asrDownloadMsg != "running" || !a.asrDownloading {
			t.Fatalf("%s abandoned model download", tc.category)
		}
	}
}

func TestAgyInteractionLaneARestoreClosesWindows(t *testing.T) {
	previous := windowCloseApplier
	t.Cleanup(func() { windowCloseApplier = previous })
	for _, mode := range []store.BackupRestoreMode{store.BackupRestoreReplace, store.BackupRestoreMerge} {
		a := newTestAppWithStore(t)
		a.player.configID = "removed"
		a.player.channel = model.Channel{model.KeyName: "old"}
		a.player.sessionActive = true
		closed := 0
		playerWin := new(mygo.Window)
		playerClosed := false
		windowCloseApplier = func(win *mygo.Window) {
			if win != playerWin || closed != 1 {
				t.Fatal("incorrect window or close order")
			}
			playerClosed = true
		}
		a.setWindowHooks(windowHooks{playerWin: func() *mygo.Window { return playerWin }, closePlayerCompanions: func() {
			closed++
			if a.player.sessionActive || a.player.channel != nil {
				t.Fatal("windows closed before clearing playback")
			}
		}})
		a.applyRestoredBackupState(mode, store.BackupRestoreSummary{})
		if closed != 1 || !playerClosed {
			t.Fatalf("mode %v closed companions %d times, player closed=%v", mode, closed, playerClosed)
		}
	}
}

type laneASecondarySurface struct {
	title   string
	redraws int
}

func (s *laneASecondarySurface) SetTitle(title string) { s.title = title }
func (*laneASecondarySurface) Restore()                {}
func (*laneASecondarySurface) Show()                   {}
func (*laneASecondarySurface) Focus()                  {}
func (s *laneASecondarySurface) Invalidate()           { s.redraws++ }

func TestAgyInteractionLaneAReusedWindowsInvalidate(t *testing.T) {
	previous := secondarySurfaceFor
	t.Cleanup(func() { secondarySurfaceFor = previous })
	m := &windowManager{app: newTestAppWithStore(t), quickWin: new(mygo.Window), scanWin: new(mygo.Window), settingsWin: new(mygo.Window), configFormWin: new(mygo.Window)}
	for _, tc := range []struct {
		win  *mygo.Window
		open func() *mygo.Window
	}{
		{m.quickWin, m.openQuickPlayWindow}, {m.scanWin, m.openScanWindow}, {m.settingsWin, m.openSettingsWindow},
		{m.configFormWin, func() *mygo.Window { return m.openConfigFormWindow("Edit") }},
	} {
		surface := new(laneASecondarySurface)
		secondarySurfaceFor = func(w *mygo.Window) secondaryWindowSurface {
			if w != tc.win {
				t.Fatal("presented the wrong window")
			}
			return surface
		}
		if tc.open() != tc.win || surface.redraws != 1 || surface.title == "" {
			t.Fatalf("reused window %q requested %d redraws", surface.title, surface.redraws)
		}
	}
}

func TestAgyInteractionLaneAForceAVSyncRestarts(t *testing.T) {
	for _, method := range []string{"toggle", "reset", "merge"} {
		t.Run(method, func(t *testing.T) {
			a := newWave21LaneBPlayer(t)
			if method == "merge" {
				a.settings.forceAVSync = true
				if err := a.persistUIState(); err != nil {
					t.Fatal(err)
				}
			}
			a.settings.forceAVSync = !a.settings.forceAVSync
			prev := a.settings.forceAVSync
			id := a.player.loadReqID
			switch method {
			case "toggle":
				a.settingsCategoryID = "video"
				view := ui.NewTester(a.settingsWindowView, 1200, 1800)
				laneAClick(t, view, "切换强制音画同步")
			case "reset":
				a.performResetSettings()
			case "merge":
				a.applyRestoredBackupState(store.BackupRestoreMerge, store.BackupRestoreSummary{})
			}
			if a.settings.forceAVSync == prev || a.player.loadReqID == id {
				t.Fatalf("force AV sync=%v, load ID %d -> %d", a.settings.forceAVSync, id, a.player.loadReqID)
			}
		})
	}
}

func TestAgyInteractionLaneANamedProxySwitch(t *testing.T) {
	a := newTestAppWithStore(t)
	a.userProxies = []model.UserProxy{{ID: "named", Name: "Test", Type: "HTTP", Host: "localhost", Port: "4321"}}
	a.settings.useCustomProxy = true
	a.settings.selectProxyID = "named"
	view := ui.NewTester(a.renderAPTVSettingsAdvanced, 900, 2000)
	for _, on := range []bool{true, false, true} {
		if view.HasText("http://localhost:4321") != on || a.settings.selectProxyID != "named" || a.settings.useCustomProxy != on {
			t.Fatalf("proxy strip did not follow switch %t; saved ID=%q", on, a.settings.selectProxyID)
		}
		laneAClick(t, view, "使用全局自定义代理")
	}
}
