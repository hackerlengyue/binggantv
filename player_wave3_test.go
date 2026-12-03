package main

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/epg"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

func TestDesktopMediaNativePiPResumeThroughBuffering(t *testing.T) {
	a, system := newDesktopMediaPowerTestApp(t)
	openDesktopMediaPowerTestChannel(a, true)
	surf := newFakeNativePlayerSurface("test-native")
	a.player.nativeSurf, a.player.nativeActive = surf, true
	reqID := a.player.loadReqID
	update := func(state string, position float64) {
		a.applyNativeSnapshot(surf, reqID, player.BackendSnapshot{
			State: state, DurationSec: 100, PositionSec: position, PiPActive: true,
		})
	}
	update("playing", 30)
	update("paused", 32)
	if a.player.playing || system.latest().State != mygo.PlaybackPaused {
		t.Fatal("native PiP pause did not update play intent and Now Playing")
	}
	update("buffering", 32)
	if a.player.playing || system.latest().State != mygo.PlaybackPaused {
		t.Fatal("PiP buffering unexpectedly started the desktop clock")
	}
	update("playing", 33.5)
	if info := system.latest(); !a.player.playing || info.State != mygo.PlaybackPlaying || info.Position != 33500*time.Millisecond {
		t.Fatalf("native PiP resume did not resync Now Playing: %+v", info)
	}

	update("buffering", 40)
	published := len(system.set)
	update("buffering", 40)
	if info := system.latest(); !a.player.playing || info.State != mygo.PlaybackPaused || info.Position != 40*time.Second || len(system.set) != published {
		t.Fatalf("rebuffer did not freeze the desktop clock: %+v", info)
	}
	update("ready", 40)
	update("playing", 43)
	if info := system.latest(); info.State != mygo.PlaybackPlaying || info.Position != 43*time.Second {
		t.Fatalf("resume did not re-anchor the desktop clock: %+v", info)
	}
}

func TestPlayerNativeCatchupEndsWithoutRendering(t *testing.T) {
	a, _ := newDesktopMediaPowerTestApp(t)
	openDesktopMediaPowerTestChannel(a, true)
	a.player.lookback = &player.LookBackSession{
		FollowsLiveTimeline: true,
		CatchupURL:          "https://example.test/replay",
	}
	surf := newFakeNativePlayerSurface("test-native")
	a.player.nativeSurf, a.player.nativeActive = surf, true
	reqID := a.player.loadReqID
	ended := player.BackendSnapshot{State: "ended", DurationSec: 60, PositionSec: 60}
	a.applyNativeSnapshot(surf, reqID, ended)
	if a.player.lookback != nil || !a.player.playing || a.player.loadReqID == reqID {
		t.Fatal("native EOF callback did not return to live")
	}
	liveReqID := a.player.loadReqID
	a.applyNativeSnapshot(surf, reqID, ended)
	if a.player.loadReqID != liveReqID {
		t.Fatal("stale native EOF restarted live playback")
	}
}

func TestPlayerRouteSetupSkipsMissingFileAndBadProxy(t *testing.T) {
	a := splitNativeTestApp(t)
	cfg := a.activeConfig()
	cfg.Type = model.ConfigTypeLocal
	surf := newFakeNativePlayerSurface("test-native")
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return surf, nil })
	callbacks := make(chan func(), 4)
	a.dispatchFn = func(fn func()) { callbacks <- fn }
	ch := model.Channel{model.KeyURL: filepath.Join(t.TempDir(), "missing.mp4")}
	ch.SetSubChannels([]model.Channel{
		{model.KeyURL: "https://example.test/bad", model.KeyHTTPProxy: "://bad-proxy"},
		{model.KeyURL: "https://example.test/working.mp4"},
	})
	a.openPlayerChannel(cfg.ID, ch, nil, nil, 0, true, nil)
	select {
	case apply := <-callbacks:
		apply()
	case <-time.After(5 * time.Second):
		t.Fatal("local file metadata did not dispatch")
	}
	if !a.player.nativeActive || a.player.activeRoute != 2 || a.player.loadErr != "" {
		t.Fatalf("backup did not attach: route=%d state=%s err=%s", a.player.activeRoute, a.player.nativeSnap.State, a.player.loadErr)
	}
}

func TestPlayerRouteFailureWrapsOnce(t *testing.T) {
	a, _ := newDesktopMediaPowerTestApp(t)
	ch := model.Channel{model.KeyURL: "https://example.test/primary"}
	ch.SetSubChannels([]model.Channel{
		{model.KeyURL: "https://example.test/alternate-1"},
		{model.KeyURL: "https://example.test/alternate-2"},
	})
	a.openPlayerChannelBuiltin("", ch, nil, nil, 0, true, nil, false, playerStartPoint{route: 2})
	for _, want := range []int{0, 1, 1} {
		a.player.loadErr = "HTTP error 404"
		a.handlePlaybackFailure(a.player.loadReqID)
		if a.player.activeRoute != want {
			t.Fatalf("active route = %d, want %d", a.player.activeRoute, want)
		}
	}
	if a.player.playing || a.player.loadErr == "" {
		t.Fatal("exhausted route chain did not terminate")
	}
}

func TestPlayerNativeAudioSelectionRestartsASROnNewTrack(t *testing.T) {
	a := newTestAppWithStore(t)
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.asrModelName = "未选择"
	a.player.channel = model.Channel{model.KeyURL: "https://example.test/live"}
	a.player.playing, a.player.subtitleMode = true, 2
	surf := newFakeNativePlayerSurface("test-native")
	a.player.nativeSurf, a.player.nativeActive = surf, true
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", AudioTracks: []player.BackendTrack{
		{ID: 12, Selected: true}, {ID: 34},
	}}
	canceled := 0
	a.player.subASRCancel = func() { canceled++ }
	a.selectPlayerAudioTrack(1)
	if canceled != 1 || a.player.subSession == nil {
		t.Fatalf("old ASR canceled %d times, replacement = %v", canceled, a.player.subSession)
	}
	// A model-free session builds the actual capture options without running FFmpeg.
	got := reflect.ValueOf(a.player.subSession).Elem().FieldByName("config").FieldByName("AudioTrackIndex").Int()
	if got != 1 {
		t.Fatalf("ASR opened track %d after selecting track 1", got)
	}
}

func TestFusionCalibrationOwnsShortcutsAndSeparatesClickSteps(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.sessionActive, a.player.playing = true, true
	a.player.channel = model.Channel{
		model.KeyName: "Fusion", model.KeyURL: "https://example.test/video",
		model.KeyFusionVideo: "https://example.test/video", model.KeyFusionAudio: "https://example.test/audio",
	}
	a.beginSubtitlePositionAdjust()
	a.openFusionCalibration()
	ex := a.playerExtra()
	if ex.subAdjustMode {
		t.Fatal("Fusion calibration left subtitle adjustment open")
	}
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	view.Key(0, ui.KeyM)
	view.Key(0, ui.KeyF)
	if a.player.muted || a.player.fullScreen {
		t.Fatal("shortcut leaked through Fusion calibration")
	}
	view.KeyDown(ui.KeyRight)
	for i := 0; i < 8; i++ {
		view.Advance(fusionCalAccelAfter / 6)
		view.KeyRepeat(0, ui.KeyRight)
	}
	view.KeyUp(ui.KeyRight)
	before := ex.fusionCalDraftMs
	if before <= 9*fusionCalStepMs {
		t.Fatalf("keyboard hold did not accelerate, got %d ms", before)
	}
	for i := 0; i < 3; i++ {
		if err := view.Click("+100"); err != nil {
			t.Fatal(err)
		}
	}
	if got := ex.fusionCalDraftMs - before; got != 3*fusionCalStepMs {
		t.Fatalf("mouse clicks adjusted by %d ms", got)
	}
	a.beginSubtitlePositionAdjust()
	if !ex.subAdjustMode || ex.fusionCalOpen || a.player.audioOffsetM != 0 {
		t.Fatal("opening subtitle adjustment did not discard Fusion calibration")
	}
}

func TestPlayerDrawerSuppressesVolumePopoverAndShowsPausedChannel(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	ch := model.Channel{model.KeyName: "Paused channel", model.KeyURL: "https://example.test/stream"}
	a.player.channel, a.player.playlist = ch, []model.Channel{ch}
	a.player.sessionActive, a.player.drawerOpen, a.player.drawerTab = true, true, 3
	a.player.playing = false
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	mute, ok := view.Find("静音")
	if !ok {
		t.Fatal("missing mute control")
	}
	view.Move(mute.X+mute.W/2, mute.Y+mute.H/2)
	if a.player.volumePopoverOpen || view.HasText("播放中") || !view.HasText("当前") {
		t.Fatalf("unexpected paused drawer at mute hover: %v", view.Texts())
	}
}

func TestPlayerSpeedChoiceSurvivesChromeHideDeadline(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.player.playing, a.player.nativeActive, a.player.sessionActive = true, true, true
	a.player.loadReqID, a.player.rateIdx = 1, 2
	surf := newFakeNativePlayerSurface("test-native")
	a.player.nativeSurf = surf
	a.player.nativeSnap.State = "playing"
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	if err := view.Click("播放设置"); err != nil {
		t.Fatal(err)
	}
	if !a.playerExtra().gearMenuOpen {
		t.Fatal("gear menu did not hold its own open state")
	}
	view.Move(-5, -5)
	view.Advance(2 * playerControlsIdleTimeout)
	if err := view.ChooseMenuItem("播放速度："+rateLabels[2], rateLabels[4]); err != nil {
		t.Fatal(err)
	}
	if a.player.rateIdx != 4 || surf.rate != rateValues[4] {
		t.Fatalf("choice was lost: index=%d surface rate=%v", a.player.rateIdx, surf.rate)
	}
}

func TestPlayerReceiverVolumeNeverPersistsOverQueuedLocalVolume(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.playbackVolume, a.player.volume = 0.4, 0.6
	a.applyPlayerAudio(true, false)
	a.saveOrdinaryAudioForDLNA()
	a.player.isDLNAReceived, a.player.volume = true, 0.9
	a.applyPlayerAudio(true, false)
	a.playerExtra().volumePersistAt = time.Now().Add(-2 * playerVolumePersistDelay)
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	if a.settings.playbackVolume != 0.6 {
		t.Fatalf("persisted volume = %v, want last local volume 0.6", a.settings.playbackVolume)
	}
	a.player.volume = 0.2
	a.applyPlayerAudio(true, false)
	view.Frame()
	if a.playerExtra().volumePersistDirty || a.settings.playbackVolume != 0.6 {
		t.Fatal("received volume queued a local settings write")
	}
}

func TestPlayerEnhancedCastOptionsKeepExplicitAudioTrack(t *testing.T) {
	a := newTestAppWithStore(t)
	opts := a.dlnaRelayStreamOptions(dlnaCastRelayTarget{
		URL:             "https://example.test/stream",
		AudioTrackIndex: 2, ExplicitAudioTrack: true,
	})
	if opts.AudioTrackIndex != 2 || !opts.ExplicitAudioTrack || !opts.ForceTransmux {
		t.Fatalf("enhanced cast discarded explicit audio selection: %+v", opts)
	}
}

func TestPlayerTranslationModeActivatesLiveTranslationAndKeepsImportedSRT(t *testing.T) {
	a := newTestAppWithStore(t)
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.asrModelName = "未选择"
	a.player.channel = model.Channel{model.KeyURL: "https://example.test/live"}
	a.player.playing, a.player.subtitleMode = true, 2
	a.startCurrentLiveSubtitleSession(0)
	first := a.player.subSession
	a.setSubtitleTranslationMode("双语", 0)
	if a.player.subtitleMode != 3 || a.player.subSession == nil || a.player.subSession == first {
		t.Fatal("choosing bilingual did not arm live translation")
	}

	path := filepath.Join(t.TempDir(), "sidecar.srt")
	if err := os.WriteFile(path, []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.loadSidecarSubtitleFile(ctx, path, a.player.loadReqID, a.player.sidecarImportSeq)
	a.setSubtitleTranslationMode("仅译文", 0)
	a.startCurrentLiveSubtitleSession(0)
	if len(a.player.subCues) != 1 || a.player.subCues[0].Text != "Hello" || a.player.subStatus != "" || a.player.subSession != nil {
		t.Fatal("changing translation settings replaced the imported track or left a persistent import banner")
	}
	view := ui.NewTester(func(c *ui.Context) { a.renderPlayerSubtitleOverlay(c, 5*time.Second) }, 960, 560)
	if view.HasText("已加载外挂字幕") {
		t.Fatal("subtitle gap re-displays the sidecar import banner")
	}
}

func TestEPGOverlapUsesOneCurrentBadge(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	now := time.Now()
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{
		{Title: "Earlier broadcast", Start: now.Add(-2 * time.Minute), Stop: now.Add(20 * time.Minute)},
		{Title: "Later broadcast", Start: now.Add(-time.Minute), Stop: now.Add(15 * time.Minute)},
	}}
	view := ui.NewTester(a.renderPlayerEPGDrawer, 680, 760)
	count := 0
	for _, txt := range view.Texts() {
		if txt == "直播中" {
			count++
		}
	}
	if count != 1 || !view.HasText("正在播放：Later broadcast") {
		t.Fatalf("overlapping guide did not match the footer: %v", view.Texts())
	}
}

func TestEPGCalendarFocusStaysOnSameProgrammeAfterInsertion(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.dispatchFn = func(func()) {}
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.Local)
	prevEPGNow := playerEPGNow
	playerEPGNow = func() time.Time { return now }
	t.Cleanup(func() { playerEPGNow = prevEPGNow })
	prog := epg.Programme{Title: "Keep focus", Start: now.Add(5 * time.Minute), Stop: now.Add(15 * time.Minute)}
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{prog}}
	previous := openEPGCalendarFile
	t.Cleanup(func() { openEPGCalendarFile = previous })
	result := make(chan string, 2)
	openEPGCalendarFile = func(path string) error {
		raw, err := os.ReadFile(path)
		_ = os.Remove(path)
		result <- string(raw)
		return err
	}
	readCalendar := func() string {
		t.Helper()
		select {
		case contents := <-result:
			return contents
		case <-time.After(4 * time.Second):
			t.Fatal("calendar action did not export")
			return ""
		}
	}
	view := ui.NewTester(a.renderPlayerEPGDrawer, 720, 760)
	if err := view.Click("加日历"); err != nil {
		t.Fatal(err)
	}
	if contents := readCalendar(); !strings.Contains(contents, "Keep focus") {
		t.Fatalf("initial calendar event = %q", contents)
	}
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{
		{Title: "Inserted above", Start: now.Add(time.Minute), Stop: now.Add(5 * time.Minute)}, prog,
	}}
	view.Frame()
	view.Key(0, ui.KeyEnter)
	if contents := readCalendar(); !strings.Contains(contents, "Keep focus") {
		t.Fatalf("calendar keyboard activation changed programme after refresh: %q", contents)
	}
}

func TestEPGForegroundRefreshUsesIntervalAndLocalMidnight(t *testing.T) {
	at := time.Date(2026, 12, 1, 21, 15, 0, 0, time.Local)
	if due := nextPlayerEPGRefresh(at, 60); !due.Equal(at.Add(time.Hour)) {
		t.Fatalf("interval deadline = %v", due)
	}
	at = at.Add(2 * time.Hour)
	if due := nextPlayerEPGRefresh(at, 60); !due.Equal(at.Add(45 * time.Minute)) {
		t.Fatalf("midnight deadline = %v", due)
	}
	a := &app{epgMgr: epg.NewManager("", time.Hour)}
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.enableEPG = true
	a.settings.refreshInterval = 60
	a.player.sessionActive, a.player.playing = true, true
	a.player.channel = model.Channel{model.KeyURL: "https://example.test/live"}
	ex := a.playerExtra()
	ex.lastLiveEPGRequest = time.Now().Add(-time.Hour)
	ex.epgSelectedDate = time.Now().AddDate(0, 0, -1)
	historical := &epg.LookupResult{Programs: []epg.Programme{{Title: "Historical"}}}
	a.player.epgResult = historical
	req := a.player.epgReqID
	view := ui.NewTester(a.tickPlayerLiveEPG, 720, 480)
	view.Frame()
	if a.player.epgReqID != req+1 || ex.liveEPGResult == nil || a.player.epgResult != historical {
		t.Fatal("foreground refresh did not reload the live guide once while preserving the selected historical day")
	}
}
