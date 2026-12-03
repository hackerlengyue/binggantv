package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/epg"
	"binggantv/internal/model"
	"binggantv/internal/subtitle"
)

func TestPlayerChromeIdleWithoutPointer(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.playing = true
	a.player.sessionActive = true
	a.player.loadReqID = 1
	a.player.nativeActive = true
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap.State = "buffering"
	tt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	visible := func(want bool) {
		t.Helper()
		if _, ok := tt.Find("静音"); ok != want {
			t.Fatalf("dock visible=%v, want %v, time=%v, texts=%v", ok, want, tt.Now(), tt.Texts())
		}
	}
	visible(true)
	tt.Advance(2 * playerControlsIdleTimeout)
	visible(true)
	a.player.nativeSnap.State = "playing"
	tt.Frame()
	tt.Advance(playerControlsIdleTimeout - time.Millisecond)
	visible(true)
	tt.Advance(time.Millisecond + playerControlsFadeDuration)
	visible(false)
	tt.Move(260, 250)
	visible(true)
}

func TestPlayerChromeHoverExitAndMenu(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.playing, a.player.nativeActive, a.player.sessionActive = true, true, true
	a.player.loadReqID = 1
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap.State = "playing"
	tt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	checkHidden := func(want bool) {
		t.Helper()
		if a.playerExtra().chrome.hidden != want {
			t.Fatalf("hidden=%v, want %v at %v", !want, want, tt.Now())
		}
	}
	mute, ok := tt.Find("静音")
	if !ok {
		t.Fatal("missing volume button")
	}
	tt.Move(mute.X+mute.W/2, mute.Y+mute.H/2)
	tt.Advance(2 * playerControlsIdleTimeout)
	checkHidden(false)
	if !a.player.volumePopoverOpen {
		t.Fatal("volume capsule did not open")
	}
	tt.Move(-5, -5)
	tt.Advance(playerControlsExitDelay - time.Millisecond)
	checkHidden(false)
	tt.Advance(time.Millisecond + playerControlsFadeDuration)
	checkHidden(true)
	if a.player.volumePopoverOpen {
		t.Fatal("volume capsule retained hover outside window")
	}
	tt.Move(300, 240)
	checkHidden(false)
	tt.Advance(playerControlsIdleTimeout - time.Millisecond)
	checkHidden(false)
	tt.Advance(time.Millisecond + playerControlsFadeDuration)
	checkHidden(true)
	tt.Move(320, 240)
	tt.RightClickAt(320, 240)
	if len(tt.Menu()) == 0 {
		t.Fatal("canvas menu did not open")
	}
	tt.Advance(2 * playerControlsIdleTimeout)
	checkHidden(false)
	tt.Key(0, ui.KeyEscape)
	if len(tt.Menu()) != 0 {
		t.Fatal("canvas menu did not close")
	}
	tt.Advance(playerControlsIdleTimeout + playerControlsFadeDuration)
	checkHidden(true)
	tt.Move(380, 15)
	tt.Advance(2 * playerControlsIdleTimeout)
	checkHidden(false)
	tt.SetWindowActive(false)
	tt.Advance(playerControlsExitDelay + playerControlsFadeDuration)
	checkHidden(true)

	// Keep the pointer stationary on the canvas while focus leaves and returns.
	tt.SetWindowActive(true)
	tt.Move(380, 240)
	tt.SetWindowActive(false)
	tt.Advance(playerControlsExitDelay + playerControlsFadeDuration)
	checkHidden(true)
	tt.SetWindowActive(true)
	checkHidden(false)
	tt.Advance(playerControlsIdleTimeout - time.Millisecond)
	checkHidden(false)
	tt.Advance(time.Millisecond + playerControlsFadeDuration)
	checkHidden(true)

	a.player.controlsHidden = true
	tt.SetWindowActive(false)
	tt.SetWindowActive(true)
	checkHidden(true)
}

func TestPlayerChromeDeadline(t *testing.T) {
	now := time.Unix(1234, 0)
	var s playerChromeState
	playing := playerChromeInput{ready: true}
	check := func(want time.Duration, hidden bool, input playerChromeInput) {
		t.Helper()
		if got := s.update(now, input); got != want || s.hidden != hidden {
			t.Fatalf("%+v: wake in %v, hidden=%t; want %v, %t", input, got, s.hidden, want, hidden)
		}
	}
	check(0, false, playerChromeInput{manual: true})
	check(playerControlsIdleTimeout, false, playing)
	now = now.Add(time.Second)
	check(2*time.Second, false, playing)
	s.interaction = true
	check(playerControlsIdleTimeout, false, playing)
	now = now.Add(playerControlsIdleTimeout)
	check(0, true, playing)
	check(0, false, playerChromeInput{ready: true, held: true, manual: true})
	check(0, true, playerChromeInput{ready: true, manual: true})
	check(0, false, playerChromeInput{ready: true, hovered: true})
	check(playerControlsExitDelay, false, playerChromeInput{ready: true, outside: true})
	now = now.Add(playerControlsExitDelay)
	check(0, true, playerChromeInput{ready: true, outside: true})
}

type recordingChromeSurface struct {
	*fakeNativePlayerSurface
	hidden bool
}

func (s *recordingChromeSurface) SetChromeHidden(hidden bool) { s.hidden = hidden }

func TestPlayerRelayChromeRestoredWhenOwnershipEnds(t *testing.T) {
	for _, tc := range []struct {
		name       string
		transition func(*app)
	}{
		{"native handoff", func(a *app) {
			a.player.nativeSurf = &recordingChromeSurface{fakeNativePlayerSurface: newFakeNativePlayerSurface(backendKindAppleplayer)}
			a.player.nativeActive = true
			a.player.nativeSnap.State = "paused"
			ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
		}},
		{"player close", func(a *app) { a.closePlayerSession() }},
		{"relay teardown", func(a *app) { a.closeActiveVideosAndRelays() }},
		{"relay teardown with retained picture", func(a *app) { a.stopPlayerPlaybackHandles(false) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestAppWithStore(t)
			win := new(mygo.Window)
			previous := applyRelayWindowChrome
			t.Cleanup(func() { applyRelayWindowChrome = previous })
			var opacity float32
			var calls int
			applyRelayWindowChrome = func(window *mygo.Window, alpha float32) bool {
				if window != win {
					t.Fatal("chrome update targeted a different window")
				}
				opacity = alpha
				calls++
				return true
			}
			a.playerExtra().relayChrome.sync(win, 0, false)
			tc.transition(a)
			if calls != 2 || opacity != 1 {
				t.Fatalf("traffic-light opacity = %g after %d updates, want 1 after hide and restore", opacity, calls)
			}
			if a.playerExtra().relayChrome != (relayWindowChrome{}) {
				t.Fatal("relay retained ownership of the traffic lights")
			}
		})
	}
}

func TestPlayerChromePlaybackTransitions(t *testing.T) {
	a := newTestAppWithStore(t)
	surface := &recordingChromeSurface{fakeNativePlayerSurface: newFakeNativePlayerSurface(backendKindAppleplayer)}
	a.player.nativeSurf = surface
	a.player.loadReqID = 1
	a.player.playing, a.player.nativeActive, a.player.sessionActive = true, true, true
	a.player.nativeSnap.State = "playing"
	tt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	waitIdle := func() {
		t.Helper()
		tt.Advance(playerControlsIdleTimeout + playerControlsFadeDuration)
		if !surface.hidden {
			t.Fatal("native chrome did not hide")
		}
		if _, ok := tt.Find("静音"); ok {
			t.Fatal("dock survived fade-out")
		}
	}
	waitIdle()
	for _, tc := range []struct {
		name   string
		change func(bool)
	}{
		{"loading", func(on bool) { a.player.loading = on }},
		{"buffering", func(on bool) {
			if on {
				a.player.nativeSnap.State = "buffering"
			} else {
				a.player.nativeSnap.State = "playing"
			}
		}},
		{"paused", func(on bool) { a.player.playing = !on }},
		{"error", func(on bool) {
			if on {
				a.player.loadErr = "offline"
			} else {
				a.player.loadErr = ""
			}
		}},
		{"drawer", func(on bool) { a.player.drawerOpen = on }},
		{"casting", func(on bool) { a.player.dlnaModalOpen = on }},
		{"calibration", func(on bool) { a.playerExtra().fusionCalOpen = on }},
		{"subtitles", func(on bool) { a.playerExtra().subAdjustMode = on }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.change(true)
			tt.Frame()
			tt.Advance(2 * playerControlsIdleTimeout)
			if surface.hidden {
				t.Fatal("chrome hidden while held")
			}
			tc.change(false)
			tt.Frame()
			tt.Advance(playerControlsIdleTimeout - time.Millisecond)
			if surface.hidden {
				t.Fatal("previous deadline carried across hold")
			}
			tt.Advance(time.Millisecond + playerControlsFadeDuration)
			if !surface.hidden {
				t.Fatal("chrome did not hide after hold")
			}
		})
	}
	a.player.loadReqID++
	tt.Frame()
	if surface.hidden {
		t.Fatal("channel switch inherited hidden chrome")
	}
	waitIdle()
	a.player.fullScreen = true
	tt.Frame()
	if surface.hidden {
		t.Fatal("fullscreen transition inherited hidden chrome")
	}
	waitIdle()
	tt.Key(0, ui.KeyH)
	if surface.hidden {
		t.Fatal("H did not reveal idle controls")
	}
	tt.Key(0, ui.KeyH)
	if !surface.hidden {
		t.Fatal("H did not hide visible controls")
	}
}

func TestPlayerChromeExitDuringSeek(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.playing, a.player.nativeActive, a.player.sessionActive = true, true, true
	a.player.loadReqID = 1
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap.State = "playing"
	a.player.nativeSnap.DurationSec = 300
	tt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	seek, ok := tt.Find("播放进度")
	if !ok {
		t.Fatal("missing seek slider")
	}
	x, y := seek.X+seek.W/2, seek.Y+seek.H/2
	tt.Move(x, y)
	tt.PressButton(0, x, y)
	tt.Move(-8, y)
	tt.Advance(playerControlsIdleTimeout + playerControlsFadeDuration)
	if !a.playerExtra().seekDragging || a.playerExtra().chrome.hidden {
		t.Fatal("seek drag lost chrome outside window")
	}
	tt.ReleaseButton(0, -8, y)
	tt.Advance(playerControlsExitDelay + playerControlsFadeDuration)
	if !a.playerExtra().chrome.hidden {
		t.Fatal("release outside did not use short exit deadline")
	}
}

func TestPlayerSubtitleOffsetOverlayAndReset(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.playing = true
	a.player.sessionActive = true
	a.player.loadReqID = 1
	a.player.subtitleMode = 1
	a.player.nativeActive = true
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap.State = "playing"
	a.player.nativeSnap.PositionSec = 4.4
	a.replacePlayerSubtitleCues([]subtitle.Cue{
		{Start: 1 * time.Second, End: 2 * time.Second, Text: "cue-early"},
		{Start: 4800 * time.Millisecond, End: 6 * time.Second, Text: "cue-late"},
	})

	now := time.Date(2026, 12, 3, 21, 0, 0, 0, time.UTC)

	// At 4.4s with 0ms offset, neither cue is active.
	tt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	if tt.HasText("cue-late") || tt.HasText("cue-early") {
		t.Fatalf("expected no active cue at 4.4s with 0ms offset; texts=%v", tt.Texts())
	}

	// Shift +500ms -> lookup at 4.9s lands in cue-late, and OSD shows +0.5s.
	a.adjustPlayerSubtitleOffset(500, now)
	if a.player.subOffsetMs != 500 {
		t.Fatalf("subOffsetMs = %d, want 500", a.player.subOffsetMs)
	}
	if got := a.playerExtra().gestureOSD.label; got != "字幕偏移 +0.5s" {
		t.Fatalf("OSD label = %q, want %q", got, "字幕偏移 +0.5s")
	}
	tt.Frame()
	if !tt.HasText("cue-late") {
		t.Fatalf("native ActiveCue did not apply +500ms offset; texts=%v", tt.Texts())
	}

	// Non-native SortedCueAt path also honors subOffsetMs.
	a.player.nativeActive = false
	a.player.isLocalFile = true
	a.player.videoStartPos = 4400 * time.Millisecond
	ttRelay := ui.NewTester(func(c *ui.Context) {
		a.renderPlayerSubtitleOverlay(c, 4400*time.Millisecond, true)
	}, 640, 360)
	if !ttRelay.HasText("cue-late") {
		t.Fatalf("SortedCueAt did not apply +500ms offset; texts=%v", ttRelay.Texts())
	}

	// Finite AI live captions also shift with subOffsetMs.
	a.player.subCues = nil
	a.player.subLiveLines = []subtitle.LiveSubtitleLine{
		{Original: "live-shifted", MediaStart: 4800 * time.Millisecond, MediaEnd: 5200 * time.Millisecond},
	}
	ttLive := ui.NewTester(func(c *ui.Context) {
		a.renderPlayerSubtitleOverlay(c, 4400*time.Millisecond, true)
	}, 640, 360)
	if !ttLive.HasText("live-shifted") {
		t.Fatalf("finite live caption did not apply +500ms offset; texts=%v", ttLive.Texts())
	}

	// Bounds clamp at ±30000ms.
	a.adjustPlayerSubtitleOffset(50000, now)
	if a.player.subOffsetMs != playerSubOffsetMaxMs {
		t.Fatalf("upper clamp = %d, want %d", a.player.subOffsetMs, playerSubOffsetMaxMs)
	}
	a.adjustPlayerSubtitleOffset(-90000, now)
	if a.player.subOffsetMs != playerSubOffsetMinMs {
		t.Fatalf("lower clamp = %d, want %d", a.player.subOffsetMs, playerSubOffsetMinMs)
	}

	// Explicit reset clears offset and arms reset OSD.
	a.resetPlayerSubtitleOffset(now)
	if a.player.subOffsetMs != 0 {
		t.Fatalf("subOffsetMs after reset = %d, want 0", a.player.subOffsetMs)
	}
	if got := a.playerExtra().gestureOSD.label; got != "字幕偏移已重置" {
		t.Fatalf("reset OSD label = %q, want %q", got, "字幕偏移已重置")
	}

	// Route/channel change and session close reset subOffsetMs to 0.
	a.adjustPlayerSubtitleOffset(500, now)
	a.resetPlayerRouteControls()
	if a.player.subOffsetMs != 0 {
		t.Fatalf("resetPlayerRouteControls left subOffsetMs = %d, want 0", a.player.subOffsetMs)
	}
	a.adjustPlayerSubtitleOffset(-500, now)
	a.closePlayerSession()
	if a.player.subOffsetMs != 0 {
		t.Fatalf("closePlayerSession left subOffsetMs = %d, want 0", a.player.subOffsetMs)
	}
}

func TestPlayerSleepTimerLifecycleAndExpiry(t *testing.T) {
	a, system := newDesktopMediaPowerTestApp(t)
	surf := newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.channel = model.Channel{model.KeyName: "CCTV-1", model.KeyURL: "http://example.invalid/live.m3u8"}
	a.player.playing = true
	a.player.sessionActive = true
	a.player.loadReqID = 1
	a.player.nativeActive = true
	a.player.nativeSurf = surf
	a.player.nativeSnap.State = "playing"
	a.syncDesktopPlaybackState()
	if system.awake != 1 {
		t.Fatalf("initial wake locks = %d, want 1", system.awake)
	}

	tt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	base := tt.Now()
	a.setPlayerSleepTimer(15*time.Minute, base)
	if !a.playerSleepTimerActive() {
		t.Fatal("sleep timer should be active after setPlayerSleepTimer")
	}
	tt.Frame()
	if !tt.HasText("定时 15:00") {
		t.Fatalf("top bar missing sleep countdown pill; texts=%v", tt.Texts())
	}

	// Canvas right-click menu exposes the active sleep timer submenu.
	tt.RightClickAt(320, 240)
	foundSleepMenu := false
	for _, item := range tt.Menu() {
		if strings.HasPrefix(item, "定时关闭") {
			foundSleepMenu = true
			break
		}
	}
	if !foundSleepMenu {
		t.Fatalf("canvas menu missing 定时关闭 submenu: %+v", tt.Menu())
	}
	tt.Key(0, ui.KeyEscape)

	// Before expiry, checkPlayerSleepTimer does not fire.
	if a.checkPlayerSleepTimer(base.Add(14*time.Minute + 59*time.Second)) {
		t.Fatal("sleep timer fired before deadline")
	}
	if !a.player.playing || system.awake != 1 {
		t.Fatalf("playback stopped early: playing=%v awake=%d", a.player.playing, system.awake)
	}

	// At deadline, checkPlayerSleepTimer stops playback, releases wake lock, and notifies cleanly.
	if !a.checkPlayerSleepTimer(base.Add(15 * time.Minute)) {
		t.Fatal("sleep timer did not fire at deadline")
	}
	if a.playerSleepTimerActive() {
		t.Fatal("sleep timer remained active after firing")
	}
	if a.player.playing {
		t.Fatal("a.player.playing remained true after sleep timer fired")
	}
	if a.player.nativeActive {
		t.Fatal("native playback remained active after sleep timer fired")
	}
	if !surf.stopped {
		t.Fatal("native surface was not stopped when sleep timer fired")
	}
	if system.awake != 0 {
		t.Fatalf("wake lock not released on sleep timer expiry: awake=%d", system.awake)
	}
	if a.player.statusHint != "定时关闭已生效，已停止播放" {
		t.Fatalf("statusHint = %q, want %q", a.player.statusHint, "定时关闭已生效，已停止播放")
	}
	if !a.playerExtra().playbackRecoveryDeferred {
		t.Fatal("playbackRecoveryDeferred should be armed so Play resumes cleanly")
	}

	// EPG program-end mode arms against active programme's Stop time and fails cleanly when none exists.
	if a.setPlayerSleepTimerAtProgramEnd(base) {
		t.Fatal("setPlayerSleepTimerAtProgramEnd should fail without active EPG programme")
	}
	progStart := base.Add(-10 * time.Minute)
	progStop := base.Add(20 * time.Minute)
	a.player.epgResult = &epg.LookupResult{
		Programs: []epg.Programme{{Title: "晚间新闻", Start: progStart, Stop: progStop}},
	}
	a.player.playing = true
	a.player.nativeActive = true
	a.player.nativeSurf = surf
	if !a.setPlayerSleepTimerAtProgramEnd(base) {
		t.Fatal("setPlayerSleepTimerAtProgramEnd failed with active future EPG programme")
	}
	ex := a.playerExtra()
	if !ex.sleepTimerAtProgramEnd || !ex.sleepTimerDeadline.Equal(progStop) {
		t.Fatalf("program-end state = (atEnd=%v, deadline=%v), want (true, %v)",
			ex.sleepTimerAtProgramEnd, ex.sleepTimerDeadline, progStop)
	}
	if a.checkPlayerSleepTimer(progStop.Add(-time.Second)) {
		t.Fatal("program-end timer fired before programme stop")
	}
	if !a.checkPlayerSleepTimer(progStop) {
		t.Fatal("program-end timer did not fire at programme stop")
	}
	if a.player.playing {
		t.Fatal("playback still playing after program-end sleep timer fired")
	}
}

func TestPlayerRoutesDrawerSpeedTestAndLatencyBadges(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.showDelay = true
	a.settings.previewTimeout = 1

	// Fast reachable local server for route 1.
	fastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n"))
	}))
	defer fastSrv.Close()

	// Closed local port for route 2 so the latency probe deterministically fails (unreachable/timeout).
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	deadAddr := deadLn.Addr().String()
	_ = deadLn.Close()

	routes := []model.Channel{
		{model.KeyName: "Test CH", model.KeyURL: fastSrv.URL + "/live1.m3u8"},
		{model.KeyName: "Test CH", model.KeyURL: "http://" + deadAddr + "/live2.m3u8"},
	}
	a.player.channel = routes[0].Clone()
	a.player.playing = true
	a.player.sessionActive = true
	a.player.drawerOpen = true
	a.player.drawerTab = 2

	tt := ui.NewTester(func(c *ui.Context) {
		a.renderPlayerRoutesDrawer(c, routes)
	}, 360, 480)

	btn, ok := tt.Find("全部测速")
	if !ok {
		t.Fatalf("routes drawer missing 全部测速 button; texts=%v", tt.Texts())
	}
	tt.ClickAt(btn.X+btn.W/2, btn.Y+btn.H/2)

	keyFast := a.channelProbeCacheKey(nil, routes[0])
	keyDead := a.channelProbeCacheKey(nil, routes[1])
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, okFast := a.previewMgr.GetLatency(keyFast)
		_, okDead := a.previewMgr.GetLatency(keyDead)
		if okFast && okDead {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	entryFast, okFast := a.previewMgr.GetLatency(keyFast)
	entryDead, okDead := a.previewMgr.GetLatency(keyDead)
	if !okFast || !entryFast.Reachable || entryFast.DelayMs <= 0 {
		t.Fatalf("fast route latency = (%+v, %v), want reachable with DelayMs > 0", entryFast, okFast)
	}
	if !okDead || entryDead.Reachable {
		t.Fatalf("dead route latency = (%+v, %v), want unreachable entry", entryDead, okDead)
	}

	tt.Frame()
	wantFastTag := formatChannelLatency(entryFast.DelayMs)
	if !tt.HasText(wantFastTag) {
		t.Fatalf("routes drawer missing reachable latency badge %q; texts=%v", wantFastTag, tt.Texts())
	}
	if !tt.HasText("超时") {
		t.Fatalf("routes drawer missing timeout badge 超时; texts=%v", tt.Texts())
	}
}
