package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/lucide"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/subtitle"
)

func TestWave12LaneARouteDrawerResetsPlaybackControls(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.settings.language = "简体中文"
	ch := model.Channel{
		model.KeyName:        "Fusion",
		model.KeyURL:         "https://example.test/video",
		model.KeyFusionVideo: "https://example.test/video",
		model.KeyFusionAudio: "https://example.test/audio",
	}
	backup := model.Channel{model.KeyURL: "https://example.test/backup"}
	ch.SetSubChannels([]model.Channel{backup})
	a.openPlayerChannelBuiltin("", ch, nil, nil, 0, true, nil, false, playerStartPoint{})
	a.openFusionCalibration()
	ex := a.playerExtra()
	a.player.audioTrackIdx, a.player.audioTrackExplicit, a.player.subTrackIdx = 3, true, 2
	split := a.splitState()
	split.slots[0].channel, split.slots[0].loading = &backup, true
	a.player.loading = true
	a.muteMainPlayerForSplit()
	if !a.player.muted || !split.mutedMainPlayerBySplit || !ex.fusionCalOpen {
		t.Fatal("expected the main player to start split-muted with Fusion calibration open")
	}

	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	view.Key(0, ui.KeyM)
	if !a.player.muted {
		t.Fatal("mute shortcut leaked through Fusion calibration")
	}
	ex.fusionCalDraftMs, ex.fusionDriftMs = 125, 35
	drawer := ui.NewTester(func(c *ui.Context) { a.renderPlayerRoutesDrawer(c, a.currentPlayerRoutes()) }, 400, 300)
	if err := drawer.Click("线路 2"); err != nil {
		t.Fatal(err)
	}
	if a.player.activeRoute != 1 || !a.player.playing {
		t.Fatalf("route=%d playing=%t after clicking backup", a.player.activeRoute, a.player.playing)
	}
	if ex.fusionCalOpen || ex.fusionCalDraftMs != 0 || ex.fusionDriftMs != 0 {
		t.Errorf("old Fusion calibration survived: open=%t draft=%d drift=%d", ex.fusionCalOpen, ex.fusionCalDraftMs, ex.fusionDriftMs)
	}
	if a.player.audioTrackIdx != 0 || a.player.audioTrackExplicit || a.player.subTrackIdx != 0 {
		t.Errorf("old track selection survived: audio=%d explicit=%t subtitle=%d", a.player.audioTrackIdx, a.player.audioTrackExplicit, a.player.subTrackIdx)
	}
	if a.player.muted || split.mutedMainPlayerBySplit || !split.globalMuted {
		t.Errorf("main player did not claim split audio: mainMuted=%t splitOwnsMute=%t splitMuted=%t", a.player.muted, split.mutedMainPlayerBySplit, split.globalMuted)
	}
	view.Frame()
	view.Key(0, ui.KeySpace)
	if a.player.playing {
		t.Fatal("play/pause shortcut stayed blocked after the route switch")
	}
	// A manual line selection can also occur while adjusting subtitle position.
	a.beginSubtitlePositionAdjust()
	drawer.Frame()
	if err := drawer.Click("线路 1（主线路）"); err != nil {
		t.Fatal(err)
	}
	if a.player.activeRoute != 0 || ex.subAdjustMode {
		t.Fatalf("route=%d subtitle adjustment=%t after returning to the main route", a.player.activeRoute, ex.subAdjustMode)
	}
}

func TestWave12LaneAPiPKeepsDisplayAwake(t *testing.T) {
	a := &app{}
	a.player.sessionActive, a.player.playing = true, true
	a.player.channel = model.Channel{model.KeyURL: "https://example.test/video"}
	a.player.nativeSurf = newFakeNativePlayerSurface("test")
	a.player.nativeActive = true
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", PiPActive: true}
	s := &desktopMediaPowerState{hooks: desktopMediaPowerHooks{playerHidden: func() bool { return true }}}
	if keep, display := a.desktopWakeRequirement(s); !keep || !display {
		t.Errorf("hidden window with PiP: keep=%t display=%t, want true/true", keep, display)
	}
	s.screenLocked = true
	if keep, display := a.desktopWakeRequirement(s); !keep || display {
		t.Errorf("locked screen with PiP: keep=%t display=%t, want true/false", keep, display)
	}
	s.screenLocked = false
	a.player.nativeSnap.PiPActive = false
	if keep, display := a.desktopWakeRequirement(s); !keep || display {
		t.Errorf("hidden window without PiP: keep=%t display=%t, want true/false", keep, display)
	}
}

func TestWave12LaneASidecarLeavesRealtimeMode(t *testing.T) {
	a := newTestAppWithStore(t)
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"
	a.settings.enableSubTranslation = true
	a.player.sessionActive = true
	a.player.channel = model.Channel{model.KeyURL: "https://example.test/video"}
	a.player.subtitleMode = 2
	surf := newFakeNativePlayerSurface("test")
	surf.SelectSubtitleTrack(4)
	a.player.nativeSurf, a.player.nativeActive = surf, true
	path := filepath.Join(t.TempDir(), "captions.srt")
	if err := os.WriteFile(path, []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n"), 0600); err != nil {
		t.Fatal(err)
	}
	a.loadSidecarSubtitleFile(context.Background(), path, a.player.loadReqID, a.player.sidecarImportSeq)
	if !a.hasImportedSubtitleCues() || a.player.subCues[0].Text != "Hello" || surf.subtitleTrack != subtitleTrackOffID {
		t.Fatal("the imported subtitle did not replace the native track")
	}
	if a.player.subtitleMode != 1 || !a.cueTranslationEnabled() {
		t.Errorf("loaded sidecar: mode=%d cue translation=%t, want mode 1 with translation", a.player.subtitleMode, a.cueTranslationEnabled())
	}
	for _, tc := range []struct {
		name   string
		tracks []player.TrackItem
		label  string
	}{
		{"automatic embedded", nil, "自动内嵌字幕"},
		{"listed embedded", []player.TrackItem{{Language: "fre", Codec: "srt"}}, "法语 · SRT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a.player.metrics = &player.StreamMetrics{SubtitleTracks: tc.tracks}
			view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
			if err := view.Click("字幕设置"); err != nil {
				t.Fatal(err)
			}
			for _, label := range []string{"关闭字幕", tc.label, "AI 实时字幕", "AI 双语翻译字幕", "外挂字幕"} {
				item, ok := view.AccessByRole(ui.RoleMenuItemCheckBox, label)
				if want := label == "外挂字幕"; !ok || item.Checked != want {
					t.Errorf("menu item %q: found=%t checked=%t, want checked=%t", label, ok, item.Checked, want)
				}
			}
			view.CloseMenu()
		})
	}
	// Bilingual mode can be kept when importing to preserve cue translation.
	// Turning translation off must leave the sidecar selected in plain track mode.
	a.player.subtitleMode = 3
	a.setSubtitleTranslationEnabled(false, 0)
	if a.player.subtitleMode != 1 || !a.hasImportedSubtitleCues() || a.cueTranslationEnabled() {
		t.Error("disabling bilingual translation did not leave the imported track active")
	}
}

func TestWave12LaneANativeSubtitleTrackLanguage(t *testing.T) {
	for _, tc := range []struct {
		lang i18n.Lang
		trk  player.BackendTrack
		want string
	}{
		{i18n.LangEn, player.BackendTrack{Name: "fre", Language: "FRE", Codec: "subrip"}, "French · SUBRIP"},
		{i18n.LangJa, player.BackendTrack{Language: "ger", Codec: "ass"}, "ドイツ語 · ASS"},
		{i18n.LangEn, player.BackendTrack{Language: "qaa"}, "QAA"},
		{i18n.LangEn, player.BackendTrack{Language: "und", Codec: "srt"}, "SRT"},
	} {
		if got := nativeSubtitleTrackLabel(tc.trk, tc.lang); got != tc.want {
			t.Errorf("native track label in %s for %q = %q, want %q", tc.lang, tc.trk.Language, got, tc.want)
		}
	}
}

func TestWave12LaneANativeSubtitleWakeAtPlaybackRate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rateIdx int
		playing bool
		wait    time.Duration
	}{
		{"half speed", 0, true, 4 * time.Second},
		{"normal speed", 2, true, 2 * time.Second},
		{"double speed", 5, true, time.Second},
		{"invalid rate", -1, true, 2 * time.Second},
		{"paused", 2, false, 4 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &app{}
			a.player.playing, a.player.rateIdx, a.player.subtitleMode = tc.playing, tc.rateIdx, 1
			a.player.nativeSurf, a.player.nativeActive = newFakeNativePlayerSurface("test"), true
			a.replacePlayerSubtitleCues([]subtitle.Cue{{Start: 3 * time.Second, End: 4 * time.Second, Text: "Next cue"}})
			var frames int
			view := ui.NewTester(func(c *ui.Context) {
				frames++
				a.renderPlayerSubtitleOverlay(c, time.Second)
			}, 640, 420)
			initialFrames := frames
			view.Advance(tc.wait - time.Millisecond)
			if frames != initialFrames {
				t.Errorf("caption repainted before %v", tc.wait)
			}
			view.Advance(time.Millisecond)
			if (frames > initialFrames) != tc.playing {
				t.Errorf("at %v, repainted=%t while playing=%t", tc.wait, frames > initialFrames, tc.playing)
			}
		})
	}
}

func TestWave12LaneANativeSubtitleWakeClampsShortIntervals(t *testing.T) {
	if delay := nativeSubtitleRepaintDelay(true, true, 0, time.Microsecond, 5); delay != time.Millisecond {
		t.Errorf("sub-millisecond cue delay=%v, want 1ms", delay)
	}
	if delay := nativeSubtitleRepaintDelay(true, false, 0, time.Second, 5); delay != 0 {
		t.Errorf("delay without a later cue=%v, want no repaint", delay)
	}
}

func TestWave12LaneAMuteIconMatchesToggle(t *testing.T) {
	var osd playerGestureOSD
	for _, tc := range []struct {
		muted bool
		want  *ui.SVG
	}{
		{true, lucide.VolumeX()},
		{false, lucide.Volume2()},
	} {
		osd.ShowMute(time.Now(), tc.muted, func(s string) string { return s })
		if osd.kind != playerGestureOSDMute || playerGestureOSDIcon(osd.kind, osd.progress) != tc.want {
			t.Errorf("mute OSD chose the wrong icon for muted=%t", tc.muted)
		}
	}
}

func TestWave12LaneAChannelSwitchClosesSubtitleAdjustment(t *testing.T) {
	a := &app{disableVideoOpen: true}
	channels := []model.Channel{
		{model.KeyURL: "https://example.test/first"},
		{model.KeyURL: "https://example.test/second"},
	}
	a.openPlayerChannelBuiltin("", channels[0], channels, nil, 0, true, nil, false, playerStartPoint{})
	a.beginSubtitlePositionAdjust()
	a.switchPlayerChannel(1, false)
	if a.player.playlistIdx != 1 || a.playerExtra().subAdjustMode {
		t.Fatalf("channel=%d subtitle adjustment=%t after switching", a.player.playlistIdx, a.playerExtra().subAdjustMode)
	}
}

func TestWave12LaneASubtitleResetTargetsDraftSurface(t *testing.T) {
	for _, tc := range []struct {
		name       string
		fullscreen bool
		defaultY   float64
	}{
		{"windowed", false, 0.85},
		{"fullscreen", true, 0.88},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &app{}
			a.player.fullScreen = tc.fullscreen
			a.beginSubtitlePositionAdjust()
			a.nudgeFloatingSubtitleCenter(0.1, -0.15)
			a.player.fullScreen = !tc.fullscreen
			a.resetFloatingSubtitlePosition()
			if x, y := a.floatingSubtitleCenter(); x != 0.5 || y != tc.defaultY {
				t.Errorf("reset draft=(%v, %v), want (0.5, %v)", x, y, tc.defaultY)
			}
			a.saveSubtitlePositionAdjust()
			a.player.fullScreen = tc.fullscreen
			if x, y := a.floatingSubtitleCenter(); x != 0.5 || y != tc.defaultY {
				t.Errorf("saved center=(%v, %v), want (0.5, %v)", x, y, tc.defaultY)
			}
		})
	}
}

func TestWave12LaneASubtitleMenuInvalidatesOtherWindows(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.subtitleMode = 1
	a.player.subCues = []subtitle.Cue{{Text: "External subtitle"}}
	var invalidations int
	a.invalidateAllFn = func() { invalidations++ }
	a.setSubtitleTranslationMode("仅译文", 0)
	if invalidations != 1 {
		t.Errorf("subtitle menu requested %d window invalidations, want 1", invalidations)
	}
}

type wave12LaneAPowerRecorder struct {
	desktopMediaPowerTestSystem
	reason string
}

func (p *wave12LaneAPowerRecorder) KeepAwake(reason string, _ bool) func() {
	p.reason = reason
	return func() {}
}

func TestWave12LaneADesktopMediaFallbacks(t *testing.T) {
	for _, lang := range []string{"en", "ja"} {
		t.Run(lang, func(t *testing.T) {
			a := &app{disableVideoOpen: true, settings: uiSettings{language: lang}}
			system := &wave12LaneAPowerRecorder{desktopMediaPowerTestSystem: desktopMediaPowerTestSystem{t: t}}
			hooks := system.hooks()
			hooks.power = system
			t.Cleanup(a.initDesktopMediaAndPowerWithHooks(hooks, func(fn func()) { fn() }))
			openDesktopMediaPowerTestChannel(a, true)
			if album := system.latest().Album; album != "Cookie TV" {
				t.Errorf("default album=%q, want Cookie TV", album)
			}
			if system.reason != desktopWakeLockReason {
				t.Errorf("fallback wake reason=%q, want %q", system.reason, desktopWakeLockReason)
			}
		})
	}
}

func TestWave12LaneANativeBadgesUseDisplayLanguage(t *testing.T) {
	for _, tc := range []struct {
		lang          string
		hardwareBadge string
		softwareBadge string
		droppedBadge  string
	}{
		{"en", "KSPlayer · HW Decode", "libmpv · SW Decode", "Dropped 42"},
		{"ja", "KSPlayer · ハードウェアデコード", "libmpv · ソフトウェアデコード", "ドロップ 42"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			a := &app{settings: uiSettings{language: tc.lang}}
			surf := newFakeNativePlayerSurface("test")
			surf.snapshot = player.BackendSnapshot{ActiveEngine: "ksplayer", HardwareDecode: true, DroppedFrames: 42}
			a.attachNativePlayer(surf, a.player.loadReqID, "", "", nil, "", true, false)
			t.Cleanup(func() { a.stopPlayerPlaybackHandles(true) })
			if got := a.player.statusHint; got != tc.hardwareBadge {
				t.Errorf("native player status=%q, want %q", got, tc.hardwareBadge)
			}
			if got := formatNativeEngineBadge("mpv", false, a.trPlayer); got != tc.softwareBadge {
				t.Errorf("software decode badge=%q, want %q", got, tc.softwareBadge)
			}
			view := ui.NewTester(func(c *ui.Context) { a.renderPlayerInfoBody(c, true) }, 640, 480)
			if !view.HasText(tc.droppedBadge) {
				t.Errorf("player info is missing %q", tc.droppedBadge)
			}
		})
	}
}
