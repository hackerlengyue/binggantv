package main

import (
	"fmt"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/dlna"
	"binggantv/internal/epg"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/subtitle"
)

// walkthroughPlayerApp builds a player with one live channel attached, a fake
// native surface and a session, which is enough for the whole retained chrome.
func walkthroughPlayerApp(t *testing.T) (*app, *fakeNativePlayerSurface, *ui.Tester) {
	t.Helper()
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.player.playlist = []model.Channel{
		{model.KeyName: "CCTV-1", model.KeyURL: "https://example.test/one.m3u8"},
		{model.KeyName: "CCTV-2", model.KeyURL: "https://example.test/two.m3u8"},
	}
	a.player.channel = a.player.playlist[0]
	a.player.sessionActive = true
	a.player.playing = true
	a.player.loadReqID = 1
	surf := newFakeNativePlayerSurface(backendKindAppleplayer)
	surf.mu.Lock()
	surf.snapshot = player.BackendSnapshot{State: "playing", DurationSec: 600, PositionSec: 30}
	surf.mu.Unlock()
	a.player.nativeSurf = surf
	a.player.nativeActive = true
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 600, PositionSec: 30}
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 540)
	tt.Frame()
	return a, surf, tt
}

func walkthroughRenders(surf *fakeNativePlayerSurface) (count int, aspect int) {
	surf.mu.Lock()
	defer surf.mu.Unlock()
	count = len(surf.renders)
	if count > 0 {
		aspect = surf.renders[count-1].aspectIdx()
	}
	return count, aspect
}

// A native engine that attaches after the first mount must mount its surface
// immediately, and a later aspect change must update that same surface in
// place instead of tearing down and recreating the native view.
func TestWalkthroughPlayerDelayedNativeSurfaceMountsAndKeepsAspectInPlace(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.channel = model.Channel{model.KeyName: "CCTV-1", model.KeyURL: "https://example.test/live.m3u8"}
	a.player.sessionActive = true
	a.player.playing = true
	a.player.loadReqID = 1
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 540)
	tt.Frame()

	surf := newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSurf = surf
	a.player.nativeActive = true
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 600, PositionSec: 30}
	// The real attach dispatches these two domains; the surface key follows
	// through the chrome watch.
	a.publishUI(changePlayerChrome | changePlayerTransport)
	tt.Frame()

	if count, aspect := walkthroughRenders(surf); count != 1 || aspect != 0 {
		t.Fatalf("delayed native attach mounted %d surfaces with aspect %d, want 1 with 0", count, aspect)
	}

	// Cover mode changes the native surface's own framing: the key must not
	// include it, so the surface is updated, not remounted.
	a.player.aspectIdx = 2
	a.publishUI(changePlayerChrome)
	tt.Frame()
	if count, aspect := walkthroughRenders(surf); count != 1 || aspect != 2 {
		t.Fatalf("aspect change remounted the native surface: %d mounts, aspect %d", count, aspect)
	}
}

// The gear menu's aspect item must update both the native binding and the
// menu's own label without a remount.
func TestWalkthroughPlayerGearMenuAspectUpdatesBindingAndLabel(t *testing.T) {
	a, surf, tt := walkthroughPlayerApp(t)
	if err := tt.Click("播放设置"); err != nil {
		t.Fatalf("open gear menu: %v", err)
	}
	if !tt.HasText("画面显示") {
		t.Fatalf("gear menu has no aspect submenu: %q", tt.Texts())
	}
	if err := tt.Click("画面显示：" + "自适应"); err != nil {
		t.Fatalf("open aspect submenu: %v", err)
	}
	if err := tt.Click("铺满"); err != nil {
		t.Fatalf("pick 铺满: %v", err)
	}
	tt.Frame()
	if a.player.aspectIdx != 2 {
		t.Fatalf("aspectIdx = %d, want 2 (铺满)", a.player.aspectIdx)
	}
	surf.mu.Lock()
	mode := surf.aspectMode
	surf.mu.Unlock()
	if mode != 2 {
		t.Fatalf("native SetAspectMode got %d, want 2", mode)
	}
	if _, aspect := walkthroughRenders(surf); aspect != 2 {
		t.Fatalf("native aspect binding reads %d, want 2", aspect)
	}
	// The menu is rebuilt from the model and must show the new aspect.
	if err := tt.Click("播放设置"); err != nil {
		t.Fatalf("reopen gear menu: %v", err)
	}
	tt.Frame()
	if !tt.HasText("画面显示：铺满") {
		t.Fatalf("gear menu label did not follow the aspect: %q", tt.Texts())
	}
}

// Switching from 双语 to 仅译文 while overlapping translated cues are on
// screen must hide both original lines immediately, with and without reduced
// motion.
func TestWalkthroughPlayerTranslatedOnlyHidesOriginalLines(t *testing.T) {
	for _, reduceMotion := range []bool{false, true} {
		t.Run(fmt.Sprintf("reduceMotion=%v", reduceMotion), func(t *testing.T) {
			a := newTestAppWithStore(t)
			a.settings.language = "简体中文"
			a.settings.enableSubTranslation = true
			a.settings.subTranslationMode = "双语"
			a.player.playlist = []model.Channel{{model.KeyName: "CCTV-1", model.KeyURL: "https://example.test/live.m3u8"}}
			a.player.channel = a.player.playlist[0]
			a.player.sessionActive = true
			a.player.playing = true
			a.player.subtitleMode = 3
			a.player.loadReqID = 1
			a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
			a.player.nativeActive = true
			a.player.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 600, PositionSec: 5}
			a.replacePlayerSubtitleCues([]subtitle.Cue{
				{Start: time.Second, End: 9 * time.Second, Text: "Original A", Translated: "译文 A"},
				{Start: 2 * time.Second, End: 8 * time.Second, Text: "Original B", Translated: "译文 B"},
			})
			opts := ui.TesterOptions{}
			if reduceMotion {
				opts = ui.TesterOptions{ReduceMotion: true}
			}
			tt := newUITesterWith(t, func() { a.playerView(nil) }, 960, 540, opts)
			tt.Frame()
			if !tt.HasText("Original A") || !tt.HasText("Original B") {
				t.Fatalf("bilingual caption missing the originals: %q", tt.Texts())
			}
			if !tt.HasText("译文 A") || !tt.HasText("译文 B") {
				t.Fatalf("bilingual caption missing the translations: %q", tt.Texts())
			}

			// Switching via the subtitle menu path must keep cached cue
			// translations intact and hide both original lines immediately.
			a.setSubtitleTranslationMode("仅译文", 5*time.Second)
			tt.Frame()
			if tt.HasText("Original A") || tt.HasText("Original B") {
				t.Fatalf("仅译文 kept an original line: %q", tt.Texts())
			}
			if !tt.HasText("译文 A") || !tt.HasText("译文 B") {
				t.Fatalf("仅译文 dropped a translation: %q", tt.Texts())
			}
		})
	}
}

// All three companion windows carry the projected channel name and must
// relabel on a channel switch without remounting.
func TestWalkthroughPlayerCompanionTitlesFollowChannel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		title string
		view  func(*app, func())
	}{
		{"info", "频道信息", (*app).playerInfoWindowView},
		{"epg", "节目单", (*app).playerEPGWindowView},
		{"cast", "投电视", (*app).playerCastWindowView},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestAppWithStore(t)
			a.settings.language = "简体中文"
			a.player.channel = model.Channel{model.KeyName: "CCTV-1", model.KeyURL: "https://example.test/one.m3u8"}
			a.player.sessionActive = true
			tt := newUITester(t, func() { tc.view(a, nil) }, 420, 560)
			tt.Frame()
			want := tc.title + " · CCTV-1"
			if !tt.HasText(want) {
				t.Fatalf("missing title %q: %q", want, tt.Texts())
			}
			a.player.channel = model.Channel{model.KeyName: "CCTV-2", model.KeyURL: "https://example.test/two.m3u8"}
			a.publishUI(changePlayerChrome)
			tt.Frame()
			if !tt.HasText(tc.title+" · CCTV-2") || tt.HasText(tc.title+" · CCTV-1") {
				t.Fatalf("title did not follow the channel: %q", tt.Texts())
			}
		})
	}
}

// The Info companion body is a snapshot: metrics, the audio delay and the
// resolved locale must all repaint it.
func TestWalkthroughPlayerInfoCompanionFollowsMetricsDelayAndLocale(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.player.channel = model.Channel{model.KeyName: "CCTV-1", model.KeyURL: "https://example.test/one.m3u8"}
	a.player.sessionActive = true
	tt := newUITester(t, func() { a.playerInfoWindowView(nil) }, 420, 620)
	tt.Frame()
	if tt.HasText("1920x1080") {
		t.Fatalf("info body showed metrics before they existed: %q", tt.Texts())
	}
	a.player.metrics = &player.StreamMetrics{Width: 1920, Height: 1080, FPS: 25, VideoBitrate: 8_000_000}
	a.publishUI(changePlayerChrome)
	tt.Frame()
	if !tt.HasText("1920x1080") {
		t.Fatalf("info body did not follow the new resolution: %q", tt.Texts())
	}
	a.player.metrics = &player.StreamMetrics{Width: 1280, Height: 720, FPS: 50, VideoBitrate: 4_000_000}
	a.publishUI(changePlayerChrome)
	tt.Frame()
	if !tt.HasText("1280x720") || tt.HasText("1920x1080") {
		t.Fatalf("info body kept the stale resolution: %q", tt.Texts())
	}

	if !tt.HasText("未微调 (0 ms)") {
		t.Fatalf("info body is missing the neutral audio delay: %q", tt.Texts())
	}
	a.player.audioOffsetM = 500
	a.publishUI(changePlayerChrome)
	tt.Frame()
	if !tt.HasText("音频延后 +500 ms") {
		t.Fatalf("info body did not follow the audio delay: %q", tt.Texts())
	}

	a.settings.language = "English"
	a.publishUI(changeAppearance)
	tt.Frame()
	if !tt.HasText("Video Info") || !tt.HasText("Channel Info · CCTV-1") {
		t.Fatalf("info body did not follow the resolved locale: %q", tt.Texts())
	}
}

// The Cast companion body must repaint on scan/cast state changes.
func TestWalkthroughPlayerCastCompanionFollowsCastState(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.player.channel = model.Channel{model.KeyName: "CCTV-1", model.KeyURL: "https://example.test/one.m3u8"}
	a.player.sessionActive = true
	tt := newUITester(t, func() { a.playerCastWindowView(nil) }, 420, 620)
	tt.Frame()
	if tt.HasText("正在投屏：") {
		t.Fatalf("cast body showed an active cast before one existed: %q", tt.Texts())
	}
	a.player.dlnaDevices = []dlna.Device{{ID: "renderer-1", FriendlyName: "Living Room TV"}}
	a.player.dlnaStatus = dlna.CastStatus{State: dlna.CastCasting, DeviceID: "renderer-1", DeviceName: "Living Room TV"}
	a.publishUI(changePlayerChrome)
	tt.Frame()
	if !tt.HasText("正在投屏：Living Room TV") {
		t.Fatalf("cast body did not follow the cast state: %q", tt.Texts())
	}
	a.player.dlnaStatus = dlna.CastStatus{}
	a.publishUI(changePlayerChrome)
	tt.Frame()
	if tt.HasText("正在投屏：Living Room TV") {
		t.Fatalf("cast body kept a stale casting status: %q", tt.Texts())
	}
}

// An XMLTV day switch filters in place and the diagnostics toggle must
// rebuild the guide; the search field's label follows the live locale.
func TestWalkthroughPlayerEPGDaysDiagnosticsAndLocale(t *testing.T) {
	now := time.Date(2026, time.December, 8, 12, 0, 0, 0, time.Local)
	origNow := playerEPGNow
	playerEPGNow = func() time.Time { return now }
	t.Cleanup(func() { playerEPGNow = origNow })
	today := time.Date(2026, time.December, 8, 0, 0, 0, 0, time.Local)
	tomorrow := today.AddDate(0, 0, 1)

	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.player.channel = model.Channel{model.KeyName: "CCTV-1", model.KeyURL: "https://example.test/one.m3u8"}
	a.player.sessionActive = true
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{
		{Title: "Tonight News", Start: today.Add(20 * time.Hour), Stop: today.Add(21 * time.Hour)},
		{Title: "Tomorrow Show", Start: tomorrow.Add(20 * time.Hour), Stop: tomorrow.Add(21 * time.Hour)},
	}}
	tt := newUITester(t, func() { a.playerEPGWindowView(nil) }, 420, 640)
	tt.Frame()
	tt.Frame()
	if !tt.HasText("Tonight News") {
		t.Fatalf("EPG drawer missing today's programme: %q", tt.Texts())
	}
	dayLabel := tomorrow.Format("02") + " " + formatAPTVEPGWeekday(tomorrow.Weekday(), func(key string) string {
		return i18n.T("简体中文", key)
	})
	if err := tt.Click(dayLabel); err != nil {
		t.Fatalf("click tomorrow's day pill %q: %v", dayLabel, err)
	}
	tt.Frame()
	if a.player.epgSelectedDay != tomorrow.Format(time.DateOnly) {
		t.Fatalf("selected day = %q, want %q", a.player.epgSelectedDay, tomorrow.Format(time.DateOnly))
	}
	if !tt.HasText("Tomorrow Show") || tt.HasText("Tonight News") {
		t.Fatalf("day switch did not filter the rows: %q", tt.Texts())
	}

	if err := tt.Click("诊断"); err != nil {
		t.Fatalf("open diagnostics: %v", err)
	}
	tt.Frame()
	if !a.player.epgDiagOpen || !tt.HasText("EPG 加载诊断详情") {
		t.Fatalf("diagnostics did not open: open=%v texts=%q", a.player.epgDiagOpen, tt.Texts())
	}
	if err := tt.Click("关闭"); err != nil {
		t.Fatalf("close diagnostics: %v", err)
	}
	tt.Frame()
	if a.player.epgDiagOpen || tt.HasText("EPG 加载诊断详情") {
		t.Fatalf("diagnostics did not close: open=%v texts=%q", a.player.epgDiagOpen, tt.Texts())
	}

	a.settings.language = "English"
	a.publishUI(changeAppearance)
	tt.Frame()
	if !tt.HasText("Search Programs") {
		t.Fatalf("EPG search label did not follow the locale: %q", tt.Texts())
	}
}

// Typing in the channel filter must not remount the chrome (the input keeps
// focus and its text), and Escape must clear the query before closing the
// drawer.
func TestWalkthroughPlayerChannelFilterStaysMountedAndEscapeClears(t *testing.T) {
	a, _, tt := walkthroughPlayerApp(t)
	a.player.drawerOpen = true
	a.player.drawerTab = 3
	a.publishUI(changePlayerChrome)
	tt.Frame()
	if err := tt.Focus("筛选播放列表频道"); err != nil {
		t.Fatalf("focus channel filter: %v", err)
	}
	tt.Type("zzz")
	tt.Frame()
	if a.player.channelFilter != "zzz" {
		t.Fatalf("channelFilter = %q, want zzz", a.player.channelFilter)
	}
	ex := a.playerExtra()
	if !ex.filterFocused || !tt.Focused("筛选播放列表频道") {
		t.Fatalf("typing lost the filter focus: ex=%v focused=%v", ex.filterFocused, tt.Focused("筛选播放列表频道"))
	}
	// Type once more after a frame: a remount would have blurred the input and
	// dropped the typed text.
	tt.Type("!")
	tt.Frame()
	if a.player.channelFilter != "zzz!" {
		t.Fatalf("filter text was lost across frames: %q", a.player.channelFilter)
	}

	tt.Key(0, ui.KeyEscape)
	if a.player.channelFilter != "" {
		t.Fatalf("Escape did not clear the filter: %q", a.player.channelFilter)
	}
	if !a.player.drawerOpen {
		t.Fatal("Escape closed the drawer while the filter had focus")
	}
}

// An unmount during a drag must never leave the dragging flags stranded, and
// unmuting mid-drag must not remount the dock away from the pointer.
func TestWalkthroughPlayerVolumeAndSeekDragsSurviveChromeChanges(t *testing.T) {
	a, _, tt := walkthroughPlayerApp(t)
	a.player.muted = true
	a.player.volume = 0
	a.player.volumePopoverOpen = true
	a.publishUI(changePlayerChrome)
	tt.Frame()
	volInfo, ok := tt.AccessByRole(ui.RoleSlider, "音量")
	if !ok {
		t.Fatalf("volume slider missing: %q", tt.Texts())
	}
	vol := volInfo.Bounds
	if vol.W <= 0 || vol.H <= 0 {
		t.Fatalf("volume slider has no bounds: %+v", vol)
	}
	from := ui.Point{X: vol.X + vol.W*0.2, Y: vol.Y + vol.H/2}
	to := ui.Point{X: vol.X + vol.W*0.7, Y: vol.Y + vol.H/2}
	tt.PressButton(from, 0, 1)
	tt.MoveTo(to)
	tt.Frame()
	if !a.playerExtra().volumeDragging {
		t.Fatal("volume drag was dropped after unmuting")
	}
	if a.player.muted {
		t.Fatal("dragging the volume did not unmute")
	}
	tt.ReleaseButton(to, 0)
	tt.Frame()
	if a.playerExtra().volumeDragging {
		t.Fatal("volume release left the dragging flag set")
	}

	// Force a chrome remount while the seek drag is live: the cleanup must
	// reset the flags rather than strand them.
	seek, ok := tt.Find("播放进度")
	if !ok {
		t.Fatalf("seek slider missing: %q", tt.Texts())
	}
	sx, sy := seek.X+seek.W/2, seek.Y+seek.H/2
	tt.MoveTo(ui.Point{X: sx, Y: sy})
	tt.Frame()
	tt.PressButton(ui.Point{X: sx, Y: sy}, 0, 1)
	tt.MoveTo(ui.Point{X: sx + 20, Y: sy})
	tt.Frame()
	if !a.playerExtra().seekDragging {
		t.Fatal("seek drag did not start")
	}
	a.player.drawerOpen = true
	a.publishUI(changePlayerChrome)
	tt.Frame()
	if a.playerExtra().seekDragging {
		t.Fatal("chrome remount stranded the seek dragging flag")
	}
	tt.ReleaseButton(ui.Point{X: sx + 20, Y: sy}, 0)
}

// The FusionSync calibration card binds its draft and reset state: a button
// press updates the overlay immediately and 归零 becomes enabled/disabled.
func TestWalkthroughPlayerFusionCalibrationOverlayIsReactive(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.player.channel = model.Channel{
		model.KeyName:        "Split",
		model.KeyIsFusion:    "1",
		model.KeyFusionVideo: "https://example.test/video.m3u8",
		model.KeyFusionAudio: "https://example.test/audio.m3u8",
	}
	a.player.sessionActive = true
	a.player.loadReqID = 1
	surf := newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSurf = surf
	a.player.nativeActive = true
	a.player.nativeSnap = player.BackendSnapshot{State: "paused"}
	a.playerExtra().fusionCalOpen = true
	a.playerExtra().fusionCalDraftMs = 0
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 540)
	tt.Frame()
	if !tt.HasText("未微调 (0 ms)") {
		t.Fatalf("calibration overlay missing the draft: %q", tt.Texts())
	}
	if err := tt.Click("+100"); err != nil {
		t.Fatalf("click +100: %v", err)
	}
	tt.Frame()
	if a.playerExtra().fusionCalDraftMs != 100 || !tt.HasText("音频延后 +100 ms") {
		t.Fatalf("+100 did not update the draft: draft=%d texts=%q", a.playerExtra().fusionCalDraftMs, tt.Texts())
	}
	if err := tt.Click("归零"); err != nil {
		t.Fatalf("click 归零: %v", err)
	}
	tt.Frame()
	if a.playerExtra().fusionCalDraftMs != 0 || !tt.HasText("未微调 (0 ms)") {
		t.Fatalf("归零 did not reset the draft: draft=%d texts=%q", a.playerExtra().fusionCalDraftMs, tt.Texts())
	}
}

// The picture adjust card's readouts and toggles are bound signals: a slider
// drag updates the value text in place and 重置全部 pushes the neutral values
// back into the card.
func TestWalkthroughPlayerVideoAdjustCardIsReactive(t *testing.T) {
	a, _, tt := walkthroughPlayerApp(t)
	a.playerExtra().videoAdjustOpen = true
	a.publishUI(changePlayerChrome)
	tt.Frame()
	bright, ok := tt.Find("亮度")
	if !ok {
		t.Fatalf("brightness slider missing: %q", tt.Texts())
	}
	from := ui.Point{X: bright.X + bright.W/2, Y: bright.Y + bright.H/2}
	to := ui.Point{X: bright.X + bright.W*0.85, Y: bright.Y + bright.H/2}
	tt.Drag(from, to)
	tt.Frame()
	got := a.player.videoColor.Brightness
	if got <= 0 {
		t.Fatalf("brightness drag did not reach the model: %d", got)
	}
	if !tt.HasText(fmt.Sprintf("%+d", got)) {
		t.Fatalf("brightness label did not follow the slider: %q", tt.Texts())
	}

	if err := tt.Click("旋转 90°"); err != nil {
		t.Fatalf("click rotate: %v", err)
	}
	if a.player.videoTransform.RotateDeg != 90 {
		t.Fatalf("rotate did not reach the model: %d", a.player.videoTransform.RotateDeg)
	}
	if err := tt.Click("重置全部"); err != nil {
		t.Fatalf("click reset: %v", err)
	}
	tt.Frame()
	if a.player.videoColor.Brightness != 0 || a.player.videoTransform.RotateDeg != 0 {
		t.Fatalf("reset left brightness %d rotate %d", a.player.videoColor.Brightness, a.player.videoTransform.RotateDeg)
	}
	if !tt.HasText("+0") {
		t.Fatalf("reset did not update the value labels: %q", tt.Texts())
	}
}

// On an AirPlay-capable surface the cast button opens its AirPlay/DLNA menu;
// every other surface opens the DLNA picker directly.
func TestWalkthroughPlayerCastButtonRoutesBySurface(t *testing.T) {
	a, _, tt := walkthroughPlayerApp(t)
	if err := tt.Click("投电视"); err != nil {
		t.Fatalf("click cast: %v", err)
	}
	tt.Frame()
	if !tt.HasText("AirPlay 投屏") || !tt.HasText("DLNA 投电视") {
		t.Fatalf("AirPlay surface did not open the cast menu: %q", tt.Texts())
	}
	if a.player.dlnaModalOpen {
		t.Fatal("AirPlay surface opened the DLNA modal instead of its menu")
	}
	tt.Key(0, ui.KeyEscape)

	// Relay playback (no native surface) has only the DLNA route.
	a.player.nativeActive = false
	a.publishUI(changePlayerChrome)
	tt.Frame()
	if err := tt.Click("投电视"); err != nil {
		t.Fatalf("click relay cast: %v", err)
	}
	tt.Frame()
	if !a.player.dlnaModalOpen {
		t.Fatalf("relay cast button did not open the DLNA picker: %q", tt.Texts())
	}
}

// An idle player parks the frame clock; an attached session keeps the fast
// clock so its frame-driven keyboard modes stay responsive.
func TestWalkthroughPlayerFrameClockParksWhenIdle(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.playlist = []model.Channel{{model.KeyName: "CCTV-1", model.KeyURL: "https://example.test/one.m3u8"}}
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 540)
	tt.Advance(500 * time.Millisecond)
	next, ok := tt.NextTimer()
	if !ok {
		t.Fatal("frame clock scheduled no timer")
	}
	if next <= playerPolishFrameInterval {
		t.Fatalf("idle player clock ticks every %v, want it parked past %v", next, playerPolishFrameInterval)
	}

	// A session (even paused) keeps the fast cadence.
	a.player.channel = a.player.playlist[0]
	a.player.sessionActive = true
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeActive = true
	a.player.nativeSnap = player.BackendSnapshot{State: "paused"}
	a.publishUI(changePlayerChrome)
	tt.Advance(playerIdleFrameInterval + 4*playerPolishFrameInterval)
	next, ok = tt.NextTimer()
	if !ok {
		t.Fatal("frame clock scheduled no timer for the session")
	}
	if next > playerIdleFrameInterval {
		t.Fatalf("a session's clock interval = %v, want the fast cadence", next)
	}
}

// A steady paused player must not republish its transport on every tick.
func TestWalkthroughPlayerTransportPublishesOnlyOnChange(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.channel = model.Channel{model.KeyName: "CCTV-1", model.KeyURL: "https://example.test/one.m3u8"}
	a.player.sessionActive = true
	a.player.loadReqID = 1
	surf := newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSurf = surf
	a.player.nativeActive = true
	a.player.nativeSnap = player.BackendSnapshot{State: "paused", DurationSec: 600, PositionSec: 30}
	dispatches := 0
	a.dispatchUIFn = func(changes uiChange, fn func()) {
		if changes&changePlayerTransport != 0 {
			dispatches++
		}
		if fn != nil {
			fn()
		}
	}
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 540)
	tt.Frame()
	before := dispatches
	tt.Advance(10 * playerPolishFrameInterval)
	if dispatches != before {
		t.Fatalf("steady paused ticks published transport %d times", dispatches-before)
	}
}

// Live resolution changes and EPG guide updates must not rebuild the chrome
// subtree or interrupt active volume/seek drags or filter/EPG typing.
func TestWalkthroughPlayerResolutionAndEPGUpdatesDoNotInterruptDragsOrTyping(t *testing.T) {
	a, _, tt := walkthroughPlayerApp(t)
	a.settings.showChannelInfo = true
	a.player.metrics = &player.StreamMetrics{Width: 1280, Height: 720, FPS: 25}
	a.player.volumePopoverOpen = true
	a.publishUI(changePlayerChrome)
	tt.Frame()

	// 1. Resolution change mid-volume-drag keeps volumeDragging active.
	volInfo, ok := tt.AccessByRole(ui.RoleSlider, "音量")
	if !ok {
		t.Fatalf("volume slider missing: %q", tt.Texts())
	}
	vFrom := ui.Point{X: volInfo.Bounds.X + volInfo.Bounds.W*0.3, Y: volInfo.Bounds.Y + volInfo.Bounds.H/2}
	vTo := ui.Point{X: volInfo.Bounds.X + volInfo.Bounds.W*0.6, Y: volInfo.Bounds.Y + volInfo.Bounds.H/2}
	tt.PressButton(vFrom, 0, 1)
	tt.MoveTo(vTo)
	tt.Frame()
	if !a.playerExtra().volumeDragging {
		t.Fatal("volume drag did not start")
	}
	a.player.metrics = &player.StreamMetrics{Width: 1920, Height: 1080, FPS: 50}
	a.publishUI(changePlayerChrome | changePlayerTransport)
	tt.Frame()
	if !a.playerExtra().volumeDragging {
		t.Fatal("resolution change interrupted volume drag")
	}
	tt.ReleaseButton(vTo, 0)
	tt.Frame()

	// 2. Resolution change mid-seek-drag keeps seekDragging active.
	a.player.volumePopoverOpen = false
	a.publishUI(changePlayerChrome)
	tt.Frame()
	seek, ok := tt.Find("播放进度")
	if !ok {
		t.Fatalf("seek slider missing: %q", tt.Texts())
	}
	sx, sy := seek.X+seek.W/2, seek.Y+seek.H/2
	tt.PressButton(ui.Point{X: sx, Y: sy}, 0, 1)
	tt.MoveTo(ui.Point{X: sx + 15, Y: sy})
	tt.Frame()
	if !a.playerExtra().seekDragging {
		t.Fatal("seek drag did not start")
	}
	a.player.metrics = &player.StreamMetrics{Width: 3840, Height: 2160, FPS: 60}
	a.publishUI(changePlayerChrome | changePlayerTransport)
	tt.Frame()
	if !a.playerExtra().seekDragging {
		t.Fatal("resolution change interrupted seek drag")
	}
	tt.ReleaseButton(ui.Point{X: sx + 15, Y: sy}, 0)
	tt.Frame()

	// 3. Resolution change while typing in channel filter keeps focus.
	a.player.drawerOpen = true
	a.player.drawerTab = 3
	a.publishUI(changePlayerChrome)
	tt.Frame()
	if err := tt.Focus("筛选播放列表频道"); err != nil {
		t.Fatalf("focus channel filter: %v", err)
	}
	tt.Type("cc")
	tt.Frame()
	a.player.metrics = &player.StreamMetrics{Width: 1280, Height: 720, FPS: 25}
	a.publishUI(changePlayerChrome | changePlayerTransport)
	tt.Frame()
	if !tt.Focused("筛选播放列表频道") {
		t.Fatal("resolution change blurred channel filter")
	}
	tt.Type("t")
	tt.Frame()
	if a.player.channelFilter != "cct" {
		t.Fatalf("channelFilter = %q, want cct", a.player.channelFilter)
	}

	// 4. EPG program-count change while typing in EPG search keeps focus.
	today := time.Now().Truncate(24 * time.Hour)
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{
		{Title: "Morning News", Start: today.Add(8 * time.Hour), Stop: today.Add(9 * time.Hour)},
	}}
	a.player.drawerTab = 1
	a.publishUI(changePlayerChrome | changePlayerGuide)
	tt.Frame()
	if err := tt.Focus("搜索节目"); err != nil {
		t.Fatalf("focus EPG search: %v", err)
	}
	tt.Type("News")
	tt.Frame()
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{
		{Title: "Morning News", Start: today.Add(8 * time.Hour), Stop: today.Add(9 * time.Hour)},
		{Title: "Evening News", Start: today.Add(18 * time.Hour), Stop: today.Add(19 * time.Hour)},
	}}
	a.playerExtra().guideRev++
	a.publishUI(changePlayerGuide | changePlayerChrome)
	tt.Frame()
	if !tt.Focused("搜索节目") {
		t.Fatal("guide update blurred EPG search")
	}
	tt.Type("!")
	tt.Frame()
	if a.playerExtra().epgSearchQuery != "News!" {
		t.Fatalf("epgSearchQuery = %q, want News!", a.playerExtra().epgSearchQuery)
	}
}
