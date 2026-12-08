package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/choice"

	"binggantv/internal/dlna"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/subtitle"
)

// TestPlayerBughuntClearPlayerExtraResetsInPlace is the P0-2 regression: the
// session state object survives closePlayerSession (mounted player chrome and
// companion windows hold its pointer), its per-session fields reset, its
// window-bound refs and signals stay, and the companion revision advances.
func TestPlayerBughuntClearPlayerExtraResetsInPlace(t *testing.T) {
	a := newApp()
	t.Cleanup(a.clearPlayerExtra)

	ex := a.playerExtra()
	var refEl ui.Element
	view := newUITester(t, func() { refEl = ui.Text("filter") }, 120, 40)
	view.Frame()

	ex.filterInputEl = refEl
	ex.epgSearchEl = refEl
	ex.epgCompanionSearchEl = refEl
	ex.filterFocused = true
	ex.epgSearchQuery = "news"
	ex.videoAdjustOpen = true
	ex.openMenuActive = true
	ex.abLoopA, ex.abLoopB = 4, 9
	ex.channelZap.AppendDigit('1', time.Now())
	ex.adjustFocusPending = true
	ex.playbackRecoveryDeferred = true
	ex.audioTrackFromNative = true
	ex.guideRev = 11
	ex.subRev = 3
	ex.playlistRev = 7
	ex.channelFitGen = 5
	ex.routeProbeRev = 2
	ex.externalHandoffSeq = 9
	ex.nativeHLS = nativeHLSChecking
	ex.displayBitrateBps = 1234
	ex.subCuesGen = 5
	ex.subEmbedGen = 4
	ex.sleepTimerGeneration = 9
	oldInFlight := ex.currentSubCueInFlight()
	oldInFlight.Store(2)
	ex.nextSubCueID = 3

	revSig := a.playerCompanionRevisionSignal()
	draftSig, driftSig, errSig := a.fusionCalSignals()
	beforeRev := ex.companionRev

	a.clearPlayerExtra()

	if got := a.playerExtra(); got != ex {
		t.Fatal("clearPlayerExtra replaced the session state instead of resetting it in place")
	}
	if ex.filterInputEl != refEl || ex.epgSearchEl != refEl || ex.epgCompanionSearchEl != refEl {
		t.Fatal("window-bound element refs were discarded")
	}
	if ex.filterFocused || ex.epgSearchQuery != "" || ex.videoAdjustOpen || ex.openMenuActive ||
		ex.adjustFocusPending || ex.playbackRecoveryDeferred || ex.audioTrackFromNative {
		t.Fatalf("session flags survived the reset: focused=%t query=%q adjust=%t menu=%t focusPending=%t deferred=%t nativeTrack=%t",
			ex.filterFocused, ex.epgSearchQuery, ex.videoAdjustOpen, ex.openMenuActive,
			ex.adjustFocusPending, ex.playbackRecoveryDeferred, ex.audioTrackFromNative)
	}
	if ex.abLoopA != -1 || ex.abLoopB != -1 || ex.channelZap.Active() {
		t.Fatalf("loop/zap state survived: A=%v B=%v zap=%q", ex.abLoopA, ex.abLoopB, ex.channelZap.digits)
	}
	if ex.nativeHLS != nativeHLSUnknown || ex.displayBitrateBps != 0 {
		t.Fatalf("telemetry survived: hls=%v bitrate=%d", ex.nativeHLS, ex.displayBitrateBps)
	}
	if ex.guideRev != 11 || ex.subRev != 3 || ex.playlistRev < 7 || ex.channelFitGen != 5 || ex.routeProbeRev != 2 {
		t.Fatalf("monotonic revision counters were reset: guide=%d sub=%d playlist=%d fit=%d probe=%d",
			ex.guideRev, ex.subRev, ex.playlistRev, ex.channelFitGen, ex.routeProbeRev)
	}
	if ex.externalHandoffSeq <= 9 {
		t.Fatalf("externalHandoffSeq = %d, want it advanced past the retired session's 9", ex.externalHandoffSeq)
	}
	// Session generations must never restart at zero: a retired worker, timer
	// callback or extraction would look current again after the next session
	// armed its own value.
	if ex.subCuesGen <= 5 || ex.subEmbedGen <= 4 || ex.sleepTimerGeneration <= 9 || ex.nextSubCueID <= 3 {
		t.Fatalf("session generations restarted: cues=%d embed=%d sleep=%d nextCue=%d",
			ex.subCuesGen, ex.subEmbedGen, ex.sleepTimerGeneration, ex.nextSubCueID)
	}
	// The in-flight counter is retired wholesale: the live session starts from
	// a brand-new counter, and the old one keeps only its retired workers.
	if live := ex.currentSubCueInFlight(); live == oldInFlight {
		t.Fatal("session reset kept the retired cue-translation counter")
	} else if got := live.Load(); got != 0 {
		t.Fatalf("new session's cue-translation counter starts at %d, want 0", got)
	}
	if got := oldInFlight.Load(); got != 2 {
		t.Fatalf("session reset mutated the retired counter to %d, want 2", got)
	}
	if ex.companionRev <= beforeRev {
		t.Fatalf("companionRev = %d, want it advanced past %d", ex.companionRev, beforeRev)
	}
	if ex.companionRevSig != revSig || revSig.Peek() != ex.companionRev {
		t.Fatalf("companion revision signal was replaced or not republished: same=%t value=%d rev=%d",
			ex.companionRevSig == revSig, revSig.Peek(), ex.companionRev)
	}
	if d, dr, e := a.fusionCalSignals(); d != draftSig || dr != driftSig || e != errSig {
		t.Fatal("FusionSync calibration bindings were replaced")
	}
}

// TestPlayerBughuntClearPlayerExtraWithoutStateIsSafe covers app teardown paths
// that clear before any playerExtra() was created.
func TestPlayerBughuntClearPlayerExtraWithoutStateIsSafe(t *testing.T) {
	a := &app{}
	a.clearPlayerExtra()
	a.clearPlayerExtra()
}

// TestPlayerBughuntMenuOpenGateClearsOnDismiss is the P1-2 regression: the
// session's open-menu gate derives from the menu buttons' Open bindings and
// clears when the menu is dismissed (the old OnCleanup inside a menu build
// never ran, so the gate stayed true forever).
func TestPlayerBughuntMenuOpenGateClearsOnDismiss(t *testing.T) {
	a, _, tt := walkthroughPlayerApp(t)
	settle := func() {
		for i := 0; i < 4; i++ {
			tt.Frame()
		}
	}

	openAndCheck := func(label, what string) {
		t.Helper()
		if err := tt.Click(label); err != nil {
			t.Fatalf("open %s: %v", what, err)
		}
		settle()
		if !a.playerExtra().openMenuActive {
			t.Fatalf("openMenuActive = false while the %s menu shows", what)
		}
	}

	dismiss := func() {
		t.Helper()
		// A press on the picture closes the drawn menu's outside layer.
		tt.ClickAt(ui.Point{X: 8, Y: 8})
		settle()
	}

	openAndCheck("播放设置", "gear")
	dismiss()
	if a.playerExtra().openMenuActive {
		t.Fatal("openMenuActive leaked after the gear menu was dismissed")
	}

	openAndCheck("字幕设置", "subtitle")
	dismiss()
	if a.playerExtra().openMenuActive {
		t.Fatal("openMenuActive leaked after the subtitle menu was dismissed")
	}
}

// TestPlayerBughuntSeekMarksFollowABLoop is the P2-1 regression: the dock's
// seek slider paints its A-B band and unity tick from ui.seekMarks, which the
// frame clock must publish (nothing else writes it).
func TestPlayerBughuntSeekMarksFollowABLoop(t *testing.T) {
	a := newApp()
	t.Cleanup(a.clearPlayerExtra)
	ex := a.playerExtra()
	ex.abLoopA, ex.abLoopB = 10, 40

	w := &windowSignals{}
	m := &playerMount{a: a, w: w, now: time.Now}
	m.p = &w.player
	w.player.seekPos = ui.NewSignal(0.0)
	w.player.volume = ui.NewSignal(0.0)
	m.ui = playerUISignals{
		seekReadout:    ui.NewSignal(""),
		hudBitrate:     ui.NewSignal(""),
		hudSpeed:       ui.NewSignal(""),
		screenshotBusy: ui.NewSignal(false),
		subtitleOn:     ui.NewSignal(false),
		seekMarks:      ui.NewSignal(aptvSliderMarks{}),
		subCenterX:     ui.NewSignal[float32](0),
		subCenterY:     ui.NewSignal[float32](0),
	}

	m.tickReadouts(time.Now(), 20*time.Second, 100*time.Second)

	want := aptvSliderMarks{ABStart: 10, ABEnd: 40, ABDuration: 100}
	if got := m.ui.seekMarks.Peek(); got != want {
		t.Fatalf("seekMarks = %+v, want %+v", got, want)
	}

	// Clearing the loop must clear the marks just the same.
	ex.abLoopA, ex.abLoopB = -1, -1
	m.tickReadouts(time.Now(), 20*time.Second, 100*time.Second)
	if got := m.ui.seekMarks.Peek(); got != (aptvSliderMarks{}) {
		t.Fatalf("cleared seekMarks = %+v, want zero", got)
	}
}

// TestPlayerBughuntSaveFusionCalibrationKeepsPlaybackWhenOffsetUnchanged is the
// P2-4 regression: saving the card without moving the offset must not reload
// playback — including a non-zero offset and HomePod compensation, whose
// effective delay is non-zero even though nothing changed — and the save
// publishes the chrome.
func TestPlayerBughuntSaveFusionCalibrationKeepsPlaybackWhenOffsetUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name    string
		offset  int
		homePod bool
	}{
		{"zero offset", 0, false},
		{"250ms offset", 250, false},
		{"zero offset with HomePod", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestAppWithStore(t)
			a.settings.language = "简体中文"
			a.settings.homePodMode = tc.homePod
			a.player.channel = model.Channel{model.KeyName: "News", model.KeyURL: "https://example.test/news.m3u8"}
			a.player.sessionActive = true
			a.player.loadReqID = 41
			a.player.audioOffsetM = tc.offset
			surf := newFakeNativePlayerSurface(backendKindAppleplayer)
			surf.mu.Lock()
			surf.snapshot = player.BackendSnapshot{State: "playing", ActiveEngine: player.EngineAVPlayer}
			surf.mu.Unlock()
			a.player.nativeSurf = surf
			a.player.nativeActive = true

			ex := a.playerExtra()
			ex.fusionCalOpen = true
			ex.fusionCalDraftMs = tc.offset
			ex.fusionCalOrigMs = tc.offset

			revSig := a.ensureRevisionSignal()
			beforeRev := revSig.Peek()

			a.saveFusionCalibrationOverlay()

			if a.player.loadReqID != 41 {
				t.Fatalf("saving an unchanged %dms offset restarted playback: loadReqID = %d, want 41", tc.offset, a.player.loadReqID)
			}
			if ex.fusionCalOpen {
				t.Fatal("saving did not close the calibration card")
			}
			if got := revSig.Peek(); got == beforeRev {
				t.Fatal("saving did not publish the player chrome")
			}
		})
	}
}

// TestPlayerBughuntCompanionTelemetryCarriesLiveFields is the P2-3/P1-9
// regression: the companion snapshot must carry the live cast/receiver and
// playback telemetry so a retained Info/Cast window repaints when it changes.
func TestPlayerBughuntCompanionTelemetryCarriesLiveFields(t *testing.T) {
	a := newApp()
	t.Cleanup(a.clearPlayerExtra)
	a.player.dlnaStatus.Error = "cast failed"
	a.player.dlnaStatus.Warning = "cast warning"
	a.player.dlnaScanErr = "scan failed"
	a.player.dlnaEnhanced = true
	a.player.dlnaMuted = true
	a.dlnaRecvRunning = true
	a.dlnaRecvAddr = "192.168.1.9:9999"
	a.dlnaRecvErr = "receiver error"
	a.player.nativeSnap.DroppedFrames = 3
	a.settings.homePodMode = true
	ex := a.playerExtra()
	ex.fusionDriftMs = 42
	ex.fusionCalSaveErr = "save failed"

	got := a.companionTelemetryNow()
	if got.dlnaError != "cast failed" || got.dlnaWarning != "cast warning" || got.dlnaScanErr != "scan failed" {
		t.Fatalf("cast status fields = (%q, %q, %q)", got.dlnaError, got.dlnaWarning, got.dlnaScanErr)
	}
	if !got.dlnaEnhanced || !got.dlnaMuted {
		t.Fatalf("cast toggles = enhanced %t muted %t", got.dlnaEnhanced, got.dlnaMuted)
	}
	if !got.dlnaRecvRunning || got.dlnaRecvAddr != "192.168.1.9:9999" || got.dlnaRecvErr != "receiver error" {
		t.Fatalf("receiver fields = (%t, %q, %q)", got.dlnaRecvRunning, got.dlnaRecvAddr, got.dlnaRecvErr)
	}
	if got.nativeDropped != 3 || got.fusionDriftMs != 42 || got.fusionCalSaveErr != "save failed" || !got.homePodMode {
		t.Fatalf("playback telemetry = dropped %d drift %d saveErr %q homePod %t",
			got.nativeDropped, got.fusionDriftMs, got.fusionCalSaveErr, got.homePodMode)
	}
	if got.speedStr != "--" {
		t.Fatalf("speedStr = %q, want the detached fallback", got.speedStr)
	}
}

// TestPlayerBughuntProjectTransportAdvancesCompanionRevision checks that the
// frame clock publishes companion telemetry, not only the chrome projection.
func TestPlayerBughuntProjectTransportAdvancesCompanionRevision(t *testing.T) {
	a := newApp()
	t.Cleanup(a.clearPlayerExtra)
	revSig := a.playerCompanionRevisionSignal()
	w := &windowSignals{}
	w.player.position = ui.NewSignal(time.Duration(0))
	w.player.duration = ui.NewSignal(time.Duration(0))
	w.player.seekPos = ui.NewSignal(0.0)
	w.player.rateIdx = ui.NewSignal(0)
	w.player.playing = ui.NewSignal(false)

	a.projectPlayerTransport(w, time.Now)
	before := revSig.Peek()
	a.player.nativeSnap.DroppedFrames = 7
	a.projectPlayerTransport(w, time.Now)
	if revSig.Peek() <= before {
		t.Fatalf("companion revision = %d, want it advanced past %d after a dropped-frame sample", revSig.Peek(), before)
	}
}

// TestPlayerBughuntDLNAReceiverSignalProjectsAsyncState is the P0-3 regression:
// the receiver switch is bound to a signal that follows the async receiver
// state, and the switch's own click still flips the signal (its OnClick is the
// CheckboxBase handler, never overwritten).
func TestPlayerBughuntDLNAReceiverSignalProjectsAsyncState(t *testing.T) {
	a := newApp()
	t.Cleanup(a.clearPlayerExtra)
	sig := ui.NewSignal(false)
	view := newUITester(t, func() {
		a.watchPlayerDLNAReceiverSignal(sig)
		sw := choice.Switch(sig, choice.SwitchProps{})
		sw.Key("pw-dlna-recv-sw").Label("本机作为 DLNA 接收端")
	}, 240, 80)
	view.Frame()

	if err := view.Click("本机作为 DLNA 接收端"); err != nil {
		t.Fatalf("click receiver switch: %v", err)
	}
	view.Frame()
	if !sig.Peek() {
		t.Fatal("the switch click did not flip its bound signal")
	}

	// A failed start republishes the real offline state, which the projection
	// mirrors back into the switch.
	a.dlnaRecvRunning = false
	a.publishUI(changePlayerChrome)
	view.Frame()
	if sig.Peek() {
		t.Fatal("receiver switch did not follow the projected offline state")
	}
	a.dlnaRecvRunning = true
	a.publishUI(changePlayerChrome)
	view.Frame()
	if !sig.Peek() {
		t.Fatal("receiver switch did not follow the projected running state")
	}
}

// TestPlayerBughuntDLNACastSlidersFollowProjection is the P1-9 regression: the
// cast body's volume and seek sliders follow projected model state, and the
// seek slider holds still while the user drags it.
func TestPlayerBughuntDLNACastSlidersFollowProjection(t *testing.T) {
	a := newApp()
	t.Cleanup(a.clearPlayerExtra)
	vol := ui.NewSignal(0.0)
	seek := ui.NewSignal(0.0)
	view := newUITester(t, func() {
		a.watchPlayerDLNAVolumeSignal(vol)
		a.watchPlayerDLNASeekSignal(seek)
	}, 120, 40)
	view.Frame()

	a.player.dlnaVolume = 40
	a.player.dlnaSeekPos = 0.5
	a.publishUI(changePlayerChrome | changePlayerTransport)
	view.Frame()
	if vol.Peek() != 40 || seek.Peek() != 0.5 {
		t.Fatalf("projected sliders = volume %v seek %v, want 40 / 0.5", vol.Peek(), seek.Peek())
	}

	// While dragging, renderer position polls must not move the thumb.
	a.dlnaCastSeek.dragging = true
	a.player.dlnaSeekPos = 0.9
	a.publishUI(changePlayerTransport)
	view.Frame()
	if seek.Peek() != 0.5 {
		t.Fatalf("seek slider moved to %v during a drag", seek.Peek())
	}
	a.dlnaCastSeek.dragging = false
	a.publishUI(changePlayerTransport)
	view.Frame()
	if seek.Peek() != 0.9 {
		t.Fatalf("seek slider = %v after the drag ended, want 0.9", seek.Peek())
	}
}

// TestPlayerVideoAdjustCardFollowsShortcutTransform is the P1-1 regression: a
// transform change from a shortcut (published as chrome) re-projects the open
// card's slider bindings instead of leaving the values it opened with.
func TestPlayerVideoAdjustCardFollowsShortcutTransform(t *testing.T) {
	a := newApp()
	t.Cleanup(a.clearPlayerExtra)
	ex := a.playerExtra()
	ex.videoAdjustOpen = true
	a.player.videoTransform = neutralPlayerVideoTransform()
	a.player.videoColor = player.VideoColor{}

	view := newUITester(t, func() {
		a.renderPlayerVideoAdjustCard(16, 34, polishTestIdentity)
	}, 480, 420)
	view.Frame()
	if !view.HasText("100%") {
		t.Fatalf("picture-adjust card has no initial zoom readout: %q", view.Texts())
	}

	transform := player.NormalizeVideoTransform(a.player.videoTransform)
	transform.Zoom = 2.5
	a.applyPlayerVideoTransform(transform)
	a.publishUI(changePlayerChrome)
	view.Frame()
	if !view.HasText("250%") {
		t.Fatalf("picture-adjust card did not follow the new zoom: %q", view.Texts())
	}
}

// TestPlayerBughuntExpiredSleepTimerCallbackIgnoresNextSession is the P0-2
// regression: the sleep timer generation is monotonic across closePlayerSession,
// so an expiry callback queued by the retired session can never match the next
// session's freshly armed timer and replace its deadline with the expired one.
func TestPlayerBughuntExpiredSleepTimerCallbackIgnoresNextSession(t *testing.T) {
	a := newApp()
	t.Cleanup(a.clearPlayerExtra)

	now := time.Date(2026, time.December, 8, 12, 0, 0, 0, time.Local)
	var jobs []func()
	power := &desktopMediaPowerState{
		started: true,
		hooks: desktopMediaPowerHooks{
			now: func() time.Time { return now },
			afterFunc: func(_ time.Duration, fn func()) func() {
				jobs = append(jobs, fn)
				return func() {}
			},
		},
	}
	desktopMediaPowerByApp.Store(a, power)
	t.Cleanup(func() { desktopMediaPowerByApp.Delete(a) })

	a.armPlayerSleepTimer(now.Add(10 * time.Minute))
	if len(jobs) != 1 {
		t.Fatalf("armed timers = %d, want 1", len(jobs))
	}
	expired := jobs[0]

	// The session closes while its expiry callback is already queued: the
	// cancel func cannot retract it.
	a.clearPlayerExtra()

	// A new session arms a 15-minute timer. Its generation must not reuse the
	// retired callback's generation (which zeroing the counter used to do).
	newDeadline := now.Add(15 * time.Minute)
	a.armPlayerSleepTimer(newDeadline)
	if len(jobs) != 2 {
		t.Fatalf("armed timers = %d, want 2", len(jobs))
	}

	expired()

	ex := a.playerExtra()
	if !ex.sleepTimerDeadline.Equal(newDeadline) {
		t.Fatalf("expired callback replaced the new deadline: got %v, want %v", ex.sleepTimerDeadline, newDeadline)
	}
	if rem, ok := a.playerSleepTimerRemaining(now); !ok || rem != 15*time.Minute {
		t.Fatalf("new sleep timer remaining = %v (%t), want 15m", rem, ok)
	}
}

// TestPlayerBughuntRetiredCueTranslationWorkerLeavesInFlightZero is the P0-2
// regression through the real worker path: closing playback while a cue
// translation runs retires the session's counter wholesale, so the worker
// finishes against its own counter and the next session's count stays at zero.
func TestPlayerBughuntRetiredCueTranslationWorkerLeavesInFlightZero(t *testing.T) {
	origFn := translateSubtitleCueFn
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	finished := make(chan struct{}, 1)
	translateSubtitleCueFn = func(ctx context.Context, tr any, text string, contextLines []string, media subtitle.MediaContext) (string, error) {
		started <- struct{}{}
		<-gate
		finished <- struct{}{}
		return "ZH:" + text, nil
	}
	t.Cleanup(func() { translateSubtitleCueFn = origFn })

	a := newTestAppWithStore(t)
	a.settings.subProvider = "MTranServer"
	a.settings.subMTranCustom = true
	a.settings.subMTranURL = "http://127.0.0.1:1"
	a.settings.subTargetLang = "简体中文"
	a.syncSubtitleTranslator()

	// Queue UI completions instead of running them: the retired worker's
	// callback must never run against a half-reset session here.
	dispatches := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatches <- fn }
	a.player.playing = true
	a.player.sessionActive = true
	a.player.loadReqID = 31
	a.player.subGen = 1
	a.player.subtitleMode = 3
	a.replacePlayerSubtitleCues([]subtitle.Cue{
		{Start: 1 * time.Second, End: 10 * time.Second, Text: "Retired worker line"},
	})

	newSubtitleOverlayHarness(t, func() {
		a.renderPlayerSubtitleOverlay(2*time.Second, true)
	}, 640, 360)

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("translation worker never started")
	}
	ex := a.playerExtra()
	oldInFlight := ex.currentSubCueInFlight()
	if got := ex.subCueInFlight.Load(); got != 1 {
		t.Fatalf("in-flight slots = %d, want 1", got)
	}

	// Close playback while the worker is still running: the live session gets
	// a brand-new zero counter.
	a.closePlayerSession()
	if got := ex.subCueInFlight.Load(); got != 0 {
		t.Fatalf("session close left in-flight slots at %d, want 0", got)
	}
	liveInFlight := ex.currentSubCueInFlight()
	if liveInFlight == oldInFlight {
		t.Fatal("session close did not retire the cue-translation counter")
	}

	close(gate)
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("translation worker never finished")
	}
	// The release runs right after translateSubtitleCueFn returns. Poll the
	// retired counter (never the live one as a synchronisation point) until
	// it settles.
	deadline := time.Now().Add(5 * time.Second)
	for oldInFlight.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := oldInFlight.Load(); got != 0 {
		t.Fatalf("retired worker left its own counter at %d, want 0", got)
	}
	if got := ex.subCueInFlight.Load(); got != 0 {
		t.Fatalf("retired worker corrupted the new session's counter to %d, want 0", got)
	}
}

// TestPlayerBughuntCueWorkerPerSessionCounterIsolatesRetiredWorker is the P0-2
// TOCTOU regression, driven deterministically through the capture/reset/
// acquire/release sequence the racy interleaving needs: the old worker's
// release handle is captured, the session resets, a new worker acquires one
// slot in the new session, and only then does the retired worker release. The
// retired release must leave the new session's count at 1, never decrement it
// to 0 while the new worker is still running.
func TestPlayerBughuntCueWorkerPerSessionCounterIsolatesRetiredWorker(t *testing.T) {
	a := newApp()
	t.Cleanup(a.clearPlayerExtra)
	ex := a.playerExtra()

	// The old session's worker captures its release handle and takes a slot.
	oldInFlight := ex.currentSubCueInFlight()
	oldInFlight.Add(1)
	if got := ex.subCueInFlight.Load(); got != 1 {
		t.Fatalf("old session in-flight = %d, want 1", got)
	}

	// Playback closes and a new session starts one cue translation.
	a.clearPlayerExtra()
	newInFlight := ex.currentSubCueInFlight()
	if newInFlight == oldInFlight {
		t.Fatal("session reset reused the retired counter")
	}
	newInFlight.Add(1)
	if got := ex.subCueInFlight.Load(); got != 1 {
		t.Fatalf("new session in-flight = %d, want 1", got)
	}

	// The preempted old worker resumes and releases its captured counter: the
	// new session's count must stay at 1.
	releasePlayerCueTranslationWorker(oldInFlight)
	if got := ex.subCueInFlight.Load(); got != 1 {
		t.Fatalf("retired worker changed the new session's in-flight count to %d, want 1", got)
	}
	if got := oldInFlight.Load(); got != 0 {
		t.Fatalf("retired worker's own counter = %d, want 0 after release", got)
	}

	// The new session's worker releases normally; only now does the live count
	// reach zero.
	releasePlayerCueTranslationWorker(newInFlight)
	if got := ex.subCueInFlight.Load(); got != 0 {
		t.Fatalf("new session's worker release left in-flight at %d, want 0", got)
	}
}

// TestPlayerBughuntCueWorkerReleaseGuard covers the guard directly: a retired
// counter's release never decrements the live count, the live counter's
// releases clamp at zero instead of going negative, and a nil handle is safe.
func TestPlayerBughuntCueWorkerReleaseGuard(t *testing.T) {
	a := newApp()
	t.Cleanup(a.clearPlayerExtra)
	ex := a.playerExtra()
	retired := ex.currentSubCueInFlight()
	retired.Store(2)
	ex.subCueInFlight.retire()
	live := ex.currentSubCueInFlight()
	live.Store(2)

	releasePlayerCueTranslationWorker(retired)
	if got := ex.subCueInFlight.Load(); got != 2 {
		t.Fatalf("retired worker release changed the live count to %d, want 2", got)
	}
	if got := retired.Load(); got != 1 {
		t.Fatalf("retired worker release left its own counter at %d, want 1", got)
	}

	releasePlayerCueTranslationWorker(live)
	releasePlayerCueTranslationWorker(live)
	releasePlayerCueTranslationWorker(live)
	releasePlayerCueTranslationWorker(nil)
	if got := ex.subCueInFlight.Load(); got != 0 {
		t.Fatalf("in-flight count after releases = %d, want 0 (clamped, never negative)", got)
	}
}

// pressCastSeekDrag presses and drags the given tester's cast seek slider to
// fraction, returning the drag point. It proves the panel's seek slider
// survives asynchronous updates without losing the pointer.
func pressCastSeekDrag(t *testing.T, tt *ui.Tester, fraction float32) ui.Point {
	t.Helper()
	info, ok := tt.AccessByRole(ui.RoleSlider, "进度")
	if !ok {
		t.Fatalf("cast seek slider missing: %q", tt.Texts())
	}
	seek := info.Bounds
	from := ui.Point{X: seek.X + seek.W*0.25, Y: seek.Y + seek.H/2}
	tt.PressButton(from, 0, 1)
	to := ui.Point{X: seek.X + seek.W*fraction, Y: seek.Y + seek.H/2}
	tt.MoveTo(to)
	return to
}

// TestPlayerBughuntCastSeekDragSurvivesCompanionTelemetry is the P1-9
// regression for the retained Cast companion: a dropped-frame sample must not
// remount the panel and destroy the seek slider mid-drag.
func TestPlayerBughuntCastSeekDragSurvivesCompanionTelemetry(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	ch := model.Channel{model.KeyName: "News", model.KeyURL: "https://example.test/live.m3u8"}
	a.player.channel = ch
	a.player.playlist = []model.Channel{ch}
	a.player.sessionActive = true
	a.player.playing = true
	a.player.loadReqID = 5
	a.dlnaCtrl = dlna.NewController(nil)
	a.player.dlnaStatus = dlna.CastStatus{State: dlna.CastCasting, DeviceID: "tv-1", DeviceName: "Living Room TV", StreamURL: ch.URL()}
	a.dlnaCastSeek.session = 1
	a.dlnaCastSeek.ctrlID = 9
	a.dlnaCastSeek.finite = true
	a.dlnaCastSeek.duration = 10 * time.Minute
	a.player.dlnaSeekPos = 0.1

	tt := newUITester(t, func() { a.playerCastWindowView(nil) }, 420, 620)
	tt.Frame()
	if !tt.HasText("正在投屏：Living Room TV") {
		t.Fatalf("cast companion did not render the active cast: %q", tt.Texts())
	}

	to := pressCastSeekDrag(t, tt, 0.5)
	if !a.dlnaCastSeek.dragging {
		t.Fatal("cast seek drag did not start")
	}
	p1 := a.player.dlnaSeekPos

	// A dropped-frame telemetry sample advances the companion snapshot. The
	// retained panel must not remount under the pointer.
	a.player.nativeSnap.DroppedFrames = 17
	a.publishUI(changePlayerChrome)
	tt.Frame()
	tt.Frame()
	if !a.dlnaCastSeek.dragging {
		t.Fatal("dropped-frame telemetry dropped the cast seek drag")
	}

	tt.MoveTo(ui.Point{X: to.X + 40, Y: to.Y})
	tt.Frame()
	p2 := a.player.dlnaSeekPos
	if p2 <= p1+0.1 {
		t.Fatalf("cast seek slider stopped tracking after telemetry: position %v -> %v", p1, p2)
	}

	tt.ReleaseButton(ui.Point{X: to.X + 40, Y: to.Y}, 0)
	tt.Frame()
	if a.dlnaCastSeek.dragging {
		t.Fatal("cast seek release left dragging set")
	}
}

// TestPlayerBughuntCastSeekDragSurvivesModalWarning is the P1-9 regression for
// the in-window Cast modal: a cast warning must not remount the modal's body,
// the slider keeps tracking, and unmounting the modal mid-drag clears the drag
// gate through its cleanup.
func TestPlayerBughuntCastSeekDragSurvivesModalWarning(t *testing.T) {
	a, _, tt := walkthroughPlayerApp(t)
	a.dlnaCtrl = dlna.NewController(nil)
	a.player.dlnaStatus = dlna.CastStatus{State: dlna.CastCasting, DeviceID: "tv-1", DeviceName: "Living Room TV", StreamURL: "https://example.test/one.m3u8"}
	a.dlnaCastSeek.session = 1
	a.dlnaCastSeek.ctrlID = 9
	a.dlnaCastSeek.finite = true
	a.dlnaCastSeek.duration = 10 * time.Minute
	a.player.dlnaSeekPos = 0.1
	a.player.dlnaModalOpen = true
	a.publishUI(changePlayerChrome)
	tt.Frame()

	to := pressCastSeekDrag(t, tt, 0.5)
	if !a.dlnaCastSeek.dragging {
		t.Fatal("modal cast seek drag did not start")
	}
	p1 := a.player.dlnaSeekPos

	a.player.dlnaStatus.Warning = "cast-warning"
	a.player.nativeSnap.DroppedFrames = 9
	a.publishUI(changePlayerChrome)
	tt.Frame()
	tt.Frame()
	if !a.dlnaCastSeek.dragging {
		t.Fatal("cast warning dropped the modal seek drag")
	}
	if !tt.HasText("cast-warning") {
		t.Fatalf("cast warning banner did not repaint: %q", tt.Texts())
	}

	tt.MoveTo(ui.Point{X: to.X + 40, Y: to.Y})
	tt.Frame()
	if p2 := a.player.dlnaSeekPos; p2 <= p1+0.1 {
		t.Fatalf("modal cast seek slider stopped tracking after the warning: position %v -> %v", p1, p2)
	}
	tt.ReleaseButton(ui.Point{X: to.X + 40, Y: to.Y}, 0)
	tt.Frame()
	if a.dlnaCastSeek.dragging {
		t.Fatal("modal cast seek release left dragging set")
	}

	// Closing the modal mid-drag unmounts the slider: its cleanup must clear
	// the gate so renderer position polls are never blocked forever.
	to = pressCastSeekDrag(t, tt, 0.6)
	if !a.dlnaCastSeek.dragging {
		t.Fatal("second modal cast seek drag did not start")
	}
	a.player.dlnaModalOpen = false
	a.publishUI(changePlayerChrome)
	tt.Frame()
	tt.Frame()
	if a.dlnaCastSeek.dragging {
		t.Fatal("closing the cast modal mid-drag stranded the dragging gate")
	}
	tt.ReleaseButton(to, 0)
}

// TestPlayerBughuntCastSeekDragSurvivesDurationTick is the P1-9 regression:
// the renderer reporting the same track one second longer (10:00 -> 10:01)
// is not structural, so the Cast panel must keep its seek slider mounted under
// the pointer, keep tracking it, and update the duration readout in place.
func TestPlayerBughuntCastSeekDragSurvivesDurationTick(t *testing.T) {
	dragThroughDurationTick := func(t *testing.T, a *app, tt *ui.Tester, what string) {
		t.Helper()
		tt.Frame()
		to := pressCastSeekDrag(t, tt, 0.5)
		if !a.dlnaCastSeek.dragging {
			t.Fatalf("%s cast seek drag did not start", what)
		}
		p1 := a.player.dlnaSeekPos
		if tt.HasText("10:01") {
			t.Fatalf("%s readout showed 10:01 before the renderer reported it: %q", what, tt.Texts())
		}

		// The renderer's next poll reports the same track as one second longer.
		// The panel is structurally unchanged: the drag must survive, the
		// slider must stay mounted, and the readout must follow live.
		a.dlnaCastSeek.duration = 10*time.Minute + time.Second
		a.publishUI(changePlayerChrome)
		tt.Frame()
		tt.Frame()
		if !a.dlnaCastSeek.dragging {
			t.Fatalf("%s duration tick dropped the cast seek drag", what)
		}
		if _, ok := tt.AccessByRole(ui.RoleSlider, "进度"); !ok {
			t.Fatalf("%s duration tick remounted the cast seek slider: %q", what, tt.Texts())
		}
		if !tt.HasText("10:01") {
			t.Fatalf("%s duration readout did not follow the renderer's 10:01: %q", what, tt.Texts())
		}

		tt.MoveTo(ui.Point{X: to.X + 40, Y: to.Y})
		tt.Frame()
		if p2 := a.player.dlnaSeekPos; p2 <= p1+0.1 {
			t.Fatalf("%s cast seek slider stopped tracking after the duration tick: %v -> %v", what, p1, p2)
		}
		tt.ReleaseButton(ui.Point{X: to.X + 40, Y: to.Y}, 0)
		tt.Frame()
		if a.dlnaCastSeek.dragging {
			t.Fatalf("%s cast seek release left dragging set", what)
		}
	}

	setupCast := func(a *app, streamURL string) {
		a.settings.language = "简体中文"
		ch := model.Channel{model.KeyName: "News", model.KeyURL: "https://example.test/live.m3u8"}
		a.player.channel = ch
		a.player.playlist = []model.Channel{ch}
		a.player.sessionActive = true
		a.player.playing = true
		a.player.loadReqID = 5
		a.dlnaCtrl = dlna.NewController(nil)
		a.player.dlnaStatus = dlna.CastStatus{State: dlna.CastCasting, DeviceID: "tv-1", DeviceName: "Living Room TV", StreamURL: streamURL}
		a.dlnaCastSeek.session = 1
		a.dlnaCastSeek.ctrlID = 9
		a.dlnaCastSeek.finite = true
		a.dlnaCastSeek.duration = 10 * time.Minute
		a.player.dlnaSeekPos = 0.1
	}

	t.Run("companion", func(t *testing.T) {
		a := newTestAppWithStore(t)
		setupCast(a, "https://example.test/live.m3u8")
		tt := newUITester(t, func() { a.playerCastWindowView(nil) }, 420, 620)
		dragThroughDurationTick(t, a, tt, "companion")
	})

	t.Run("modal", func(t *testing.T) {
		a, _, tt := walkthroughPlayerApp(t)
		setupCast(a, "https://example.test/one.m3u8")
		a.player.dlnaModalOpen = true
		a.publishUI(changePlayerChrome)
		dragThroughDurationTick(t, a, tt, "modal")
	})
}

// TestPlayerBughuntCastSeekDragCancelsOnTrackAdvance is the T9-R4 regression:
// a cast seek drag held while the renderer advances from a 10:00 track to a new
// 20:00 track must never seek the new track. The track generation is part of
// the Cast panel's structure key (so the slider remounts) and the seek callback
// refuses a change from a slider mounted for another track, while a fresh press
// on the new track seeks cleanly. The T9-R5 regression follows: a click focuses
// the new track's slider and its arrows seek within the mounted generation
// (Right one step out, Left back), even though no drag is held.
func TestPlayerBughuntCastSeekDragCancelsOnTrackAdvance(t *testing.T) {
	const (
		uriA = "http://192.0.2.74/track-a.mp4"
		uriB = "http://192.0.2.74/track-b.mp4"
	)

	runCase := func(t *testing.T, companion bool, nextDurStr string, nextDur time.Duration, wantMid, wantRight, wantFar string) {
		t.Helper()
		var (
			a  *app
			tt *ui.Tester
		)
		if companion {
			a = newTestAppWithStore(t)
		} else {
			a, _, tt = walkthroughPlayerApp(t)
		}
		t.Cleanup(func() {
			if a.dlnaCtrl != nil {
				_ = a.dlnaCtrl.Stop(context.Background())
			}
		})
		// The queued dispatcher keeps every background callback (cast
		// completion, renderer position polls) on this test goroutine, the one
		// that owns the Tester, so the repro below is deterministic.
		installQueuedTestDispatcher(a)
		fake := newFakeDLNACastRenderer(t)
		a.dlnaCtrl.SetPollInterval(20 * time.Millisecond)

		a.settings.language = "简体中文"
		chA := model.Channel{
			model.KeyName:              "Track A",
			model.KeyURL:               uriA,
			model.KeyMediaMode:         "vod",
			model.KeySkipGlobalHeaders: "1",
			model.KeySourceDirectProxy: "1",
		}
		chB := model.Channel{
			model.KeyName:              "Track B",
			model.KeyURL:               uriB,
			model.KeyMediaMode:         "vod",
			model.KeySkipGlobalHeaders: "1",
			model.KeySourceDirectProxy: "1",
		}
		chA.EnsureKey()
		chB.EnsureKey()
		a.player.channel = chA
		a.player.playlist = []model.Channel{chA, chB}
		a.player.playlistIdx = 0
		a.player.sessionActive = true
		a.player.knownDuration = 10 * time.Minute
		a.player.dlnaEnhanced = false
		a.publishUI(changePlayerChrome)

		fake.mu.Lock()
		fake.trackDuration = "00:10:00"
		fake.mu.Unlock()
		a.dispatchFn(func() { a.castToDLNADeviceAsync(fake.device("uuid:t9r4-tv")) })
		waitUntilCondition(t, 3*time.Second, func() bool {
			drainQueuedTestDispatcher(a)
			if a.player.dlnaStatus.Error != "" {
				t.Fatalf("cast failed: %s", a.player.dlnaStatus.Error)
			}
			return a.player.dlnaStatus.State == dlna.CastCasting && a.dlnaCastSeek.session != 0
		}, "cast to enter CastCasting")
		if seekable, dur := a.activeDLNACastSeekWindow(true, a.effectivePlayerDuration()); !seekable || dur != 10*time.Minute {
			t.Fatalf("initial cast seek window = (%v, %v), want (true, 10m)", seekable, dur)
		}

		if companion {
			tt = newUITester(t, func() { a.playerCastWindowView(nil) }, 420, 620)
		} else {
			a.player.dlnaModalOpen = true
			a.publishUI(changePlayerChrome)
		}
		tt.Frame()
		tt.Frame()
		if _, ok := tt.AccessByRole(ui.RoleSlider, "进度"); !ok {
			t.Fatalf("cast seek slider missing: %q", tt.Texts())
		}

		keyBefore := a.playerCastStructureNow(i18n.LangZhHans, 10*time.Minute)

		// Press and drag Track A's 10:00 slider, keeping the button held.
		to := pressCastSeekDrag(t, tt, 0.5)
		if !a.dlnaCastSeek.dragging {
			t.Fatal("cast seek drag did not start")
		}
		waitUntilCondition(t, 3*time.Second, func() bool {
			drainQueuedTestDispatcher(a)
			fake.mu.Lock()
			n := len(fake.seekTargets)
			fake.mu.Unlock()
			return n > 0 && !a.player.dlnaSeekInFlight && !a.player.dlnaSeekHasPending
		}, "the held drag's Seeks on Track A to reach the renderer")
		fake.mu.Lock()
		baseline := len(fake.seekTargets)
		fake.mu.Unlock()

		// The renderer advances to a new track while the button is held.
		genBefore := a.dlnaCastSeek.trackGen
		fake.mu.Lock()
		fake.currentURI = uriB
		fake.trackDuration = nextDurStr
		fake.relTime = "00:00:00"
		fake.mu.Unlock()
		waitUntilCondition(t, 3*time.Second, func() bool {
			drainQueuedTestDispatcher(a)
			return a.dlnaCastSeek.trackGen > genBefore && a.dlnaCastSeek.duration == nextDur
		}, "renderer track advance to "+nextDurStr)
		if a.dlnaCastSeek.dragging {
			t.Fatal("the track advance did not cancel the held cast seek drag")
		}

		assertNoNewSeek := func(where string) {
			t.Helper()
			if a.player.dlnaSeekInFlight || a.player.dlnaSeekHasPending {
				t.Fatalf("%s: the held drag queued a Seek on the new track", where)
			}
			drainQueuedTestDispatcher(a)
			fake.mu.Lock()
			got := append([]string(nil), fake.seekTargets[baseline:]...)
			fake.mu.Unlock()
			if len(got) != 0 {
				t.Fatalf("%s: the held drag sought the new track: %v", where, got)
			}
		}

		// Before the panel repaints, the pointer is still pressed on the retired
		// 10:00 slider. Its change alone must not seek the 20:00 track.
		info, ok := tt.AccessByRole(ui.RoleSlider, "进度")
		if !ok {
			t.Fatalf("cast seek slider missing before the remount: %q", tt.Texts())
		}
		far := ui.Point{X: info.Bounds.X + info.Bounds.W, Y: info.Bounds.Y + info.Bounds.H/2}
		tt.MoveTo(far)
		assertNoNewSeek("held pointer move before the panel remounts")
		keyAfter := a.playerCastStructureNow(i18n.LangZhHans, 10*time.Minute)
		if keyAfter.trackGen != a.dlnaCastSeek.trackGen || keyAfter == keyBefore {
			t.Fatalf("track advance did not change the cast structure key: before=%+v after=%+v gen=%d",
				keyBefore, keyAfter, a.dlnaCastSeek.trackGen)
		}
		tt.Frame()

		// The generation is structural: the panel remounts the slider on the new
		// track. The still-held pointer must not drag the new thumb either.
		info, ok = tt.AccessByRole(ui.RoleSlider, "进度")
		if !ok {
			t.Fatalf("track advance removed the cast seek slider: %q", tt.Texts())
		}
		far = ui.Point{X: info.Bounds.X + info.Bounds.W, Y: info.Bounds.Y + info.Bounds.H/2}
		tt.MoveTo(far)
		tt.Frame()
		assertNoNewSeek("held pointer move over the remounted slider")
		tt.ReleaseButton(far, 0)
		tt.Frame()
		assertNoNewSeek("held pointer release")
		if a.dlnaCastSeek.dragging {
			t.Fatal("cast seek release left dragging set")
		}

		// A plain click on the new track still seeks: the press starts the drag
		// before the slider writes the clicked value, so the guard admits it.
		info, ok = tt.AccessByRole(ui.RoleSlider, "进度")
		if !ok {
			t.Fatalf("cast seek slider missing before the click: %q", tt.Texts())
		}
		mid := ui.Point{X: info.Bounds.X + info.Bounds.W*0.5, Y: info.Bounds.Y + info.Bounds.H/2}
		tt.ClickAt(mid)
		waitUntilCondition(t, 3*time.Second, func() bool {
			drainQueuedTestDispatcher(a)
			fake.mu.Lock()
			n := len(fake.seekTargets)
			fake.mu.Unlock()
			return n > baseline && !a.player.dlnaSeekInFlight && !a.player.dlnaSeekHasPending
		}, "a click's Seek on "+nextDurStr+" to reach the renderer")
		fake.mu.Lock()
		clicked := fake.seekTargets[len(fake.seekTargets)-1]
		fake.mu.Unlock()
		if clicked != wantMid {
			t.Fatalf("a click at the middle of the new track sought %q, want %s", clicked, wantMid)
		}

		// The click left the new track's slider focused. Its arrows are user
		// changes that never come from a drag, and they belong to the mounted
		// track generation: Right seeks one step (a hundredth of the range)
		// further than the click, and Left seeks back to it.
		seekByArrow := func(key ui.Key) string {
			t.Helper()
			fake.mu.Lock()
			before := len(fake.seekTargets)
			fake.mu.Unlock()
			tt.Key(0, key)
			waitUntilCondition(t, 3*time.Second, func() bool {
				drainQueuedTestDispatcher(a)
				fake.mu.Lock()
				n := len(fake.seekTargets)
				fake.mu.Unlock()
				return n > before && !a.player.dlnaSeekInFlight && !a.player.dlnaSeekHasPending
			}, "an arrow key's Seek on "+nextDurStr+" to reach the renderer")
			fake.mu.Lock()
			last := fake.seekTargets[len(fake.seekTargets)-1]
			fake.mu.Unlock()
			return last
		}
		if got := seekByArrow(ui.KeyRight); got != wantRight {
			t.Fatalf("Right arrow after click-focus sought %q on %s, want %s", got, nextDurStr, wantRight)
		}
		if got := seekByArrow(ui.KeyLeft); got != wantMid {
			t.Fatalf("Left arrow after click-focus sought %q on %s, want %s", got, nextDurStr, wantMid)
		}

		// A fresh press on the new track starts a clean drag and seeks it.
		to = pressCastSeekDrag(t, tt, 1.0)
		if !a.dlnaCastSeek.dragging {
			t.Fatal("a fresh press on the new track did not start a cast seek drag")
		}
		if !a.player.dlnaSeekInFlight {
			t.Fatal("a fresh press on the new track queued no Seek")
		}
		waitUntilCondition(t, 3*time.Second, func() bool {
			drainQueuedTestDispatcher(a)
			fake.mu.Lock()
			n := len(fake.seekTargets)
			fake.mu.Unlock()
			return n > baseline && !a.player.dlnaSeekInFlight && !a.player.dlnaSeekHasPending
		}, "the fresh drag's Seek on "+nextDurStr+" to reach the renderer")
		fake.mu.Lock()
		last := fake.seekTargets[len(fake.seekTargets)-1]
		fake.mu.Unlock()
		if last != wantFar {
			t.Fatalf("fresh drag at the far right sought %q on %s, want %s", last, nextDurStr, wantFar)
		}
		tt.ReleaseButton(to, 0)
		tt.Frame()
		if a.dlnaCastSeek.dragging {
			t.Fatal("fresh cast seek release left dragging set")
		}
	}

	t.Run("companion", func(t *testing.T) {
		runCase(t, true, "00:20:00", 20*time.Minute, "00:10:00", "00:10:12", "00:20:00")
	})
	t.Run("modal", func(t *testing.T) {
		runCase(t, false, "00:20:00", 20*time.Minute, "00:10:00", "00:10:12", "00:20:00")
	})
	t.Run("companion_same_duration", func(t *testing.T) {
		runCase(t, true, "00:10:00", 10*time.Minute, "00:05:00", "00:05:06", "00:10:00")
	})
	t.Run("modal_same_duration", func(t *testing.T) {
		runCase(t, false, "00:10:00", 10*time.Minute, "00:05:00", "00:05:06", "00:10:00")
	})
}

// TestPlayerBughuntVolumePopoverSeamHoverClears is the P2-2 regression: the
// volume capsule's hover bridge is recomputed every tick, so leaving the seam
// sideways onto the picture closes the popover instead of stranding it open.
func TestPlayerBughuntVolumePopoverSeamHoverClears(t *testing.T) {
	a := newApp()
	t.Cleanup(a.clearPlayerExtra)
	size := ui.NewSignal(ui.Size{Width: 960, Height: 540})
	w := &windowSignals{size: size}
	m := &playerMount{
		a: a, w: w, p: &w.player,
		ui: playerUISignals{
			fade:          ui.NewSignal[float32](1),
			paintControls: ui.NewSignal(true),
			chromeHidden:  ui.NewSignal(false),
		},
	}
	m.rightPillW = 120
	m.pointerInside = true
	a.player.volumePopoverOpen = true

	// Hover the Mute button, then resize the window and enter the seam.
	m.volBtnHovered = true
	m.tickChrome(time.Unix(1000, 0), false, true, true)
	m.volBtnHovered = false
	size.Set(ui.Size{Width: 1000, Height: 540})
	m.pointerX, m.pointerY = 760, 489 // inside [w-dockInset-rightPillW, w-dockInset] x [h-56, h-46]
	m.tickChrome(time.Unix(1000, 1), false, true, true)
	if !m.volSeamHovered {
		t.Fatal("tick did not track the pointer inside the bridge seam")
	}
	if !a.player.volumePopoverOpen {
		t.Fatal("hovering the bridge seam closed the volume popover")
	}

	// Move sideways off the seam onto the video, still inside the window.
	m.pointerX, m.pointerY = 300, 300
	m.tickChrome(time.Unix(1000, 2), false, true, true)
	if m.volSeamHovered {
		t.Fatal("seam hover stayed set after the pointer left the seam")
	}
	if a.player.volumePopoverOpen {
		t.Fatal("volume popover stayed stuck open after leaving the seam onto the video")
	}
}

// TestPlayerBughuntVolumePopoverClosesOntoSeekBar is the P2-2 regression for
// the path the tick's coordinate check missed: the playback seek slider is the
// innermost element following the pointer, so the root's move tracker never
// sees a move onto it. The slider must mirror the window point itself, or the
// frame clock keeps reading the seam's stale coordinates and strands the
// volume popover open.
func TestPlayerBughuntVolumePopoverClosesOntoSeekBar(t *testing.T) {
	a, _, tt := walkthroughPlayerApp(t)

	// Hover Mute at 960x540: the capsule opens.
	mute, ok := tt.Find("静音")
	if !ok {
		t.Fatalf("missing volume button: %q", tt.Texts())
	}
	muteAt := ui.Point{X: mute.X + mute.W/2, Y: mute.Y + mute.H/2}
	tt.MoveTo(muteAt)
	tt.Frame()
	tt.Frame()
	if !a.player.volumePopoverOpen {
		t.Fatal("hovering Mute did not open the volume popover")
	}

	// Resize, then re-enter through the seam at the new width.
	tt.Resize(1000, 540)
	tt.Frame()
	mute, ok = tt.Find("静音")
	if !ok {
		t.Fatalf("missing volume button after resize: %q", tt.Texts())
	}
	muteX := mute.X + mute.W/2
	tt.MoveTo(ui.Point{X: muteX, Y: mute.Y + mute.H/2})
	tt.Frame()
	tt.Frame()
	if !a.player.volumePopoverOpen {
		t.Fatal("the volume popover did not reopen after the resize")
	}
	seamAt := ui.Point{X: muteX, Y: 540 - 51} // pw-vol-seam: [h-56, h-46]
	tt.MoveTo(seamAt)
	tt.Frame()
	tt.Frame()
	if !a.player.volumePopoverOpen {
		t.Fatal("moving through the bridge seam closed the volume popover")
	}

	// Into the capsule itself: it stays open.
	vol, ok := tt.AccessByRole(ui.RoleSlider, "音量")
	if !ok {
		t.Fatalf("volume capsule slider missing: %q", tt.Texts())
	}
	tt.MoveTo(ui.Point{X: vol.Bounds.X + vol.Bounds.W/2, Y: vol.Bounds.Y + vol.Bounds.H/2})
	tt.Frame()
	tt.Frame()
	if !a.player.volumePopoverOpen {
		t.Fatal("moving into the volume capsule closed the popover")
	}

	// Back to the seam, then left onto the playback seek bar: the popover must
	// close cleanly.
	tt.MoveTo(seamAt)
	tt.Frame()
	tt.Frame()
	if !a.player.volumePopoverOpen {
		t.Fatal("returning to the bridge seam closed the volume popover")
	}
	seek, ok := tt.AccessByRole(ui.RoleSlider, "播放进度")
	if !ok {
		t.Fatalf("playback seek bar missing: %q", tt.Texts())
	}
	tt.MoveTo(ui.Point{X: seek.Bounds.X + seek.Bounds.W/2, Y: seek.Bounds.Y + seek.Bounds.H/2})
	tt.Frame()
	tt.Frame()
	if a.player.volumePopoverOpen {
		t.Fatal("moving left from the seam onto the playback seek bar left the volume popover stuck open")
	}
}

// TestPlayerBughuntDirectCastRefusesStaticSystemProxySynchronously is the P1-11
// regression: with system proxy use enabled and HTTPS_PROXY set, a direct cast
// is refused on the UI thread before it enters "preparing", and only the
// background worker ever evaluates the native PAC resolver.
func TestPlayerBughuntDirectCastRefusesStaticSystemProxySynchronously(t *testing.T) {
	for _, key := range []string{
		"HTTP_PROXY", "http_proxy", "Http_Proxy",
		"HTTPS_PROXY", "https_proxy", "Https_Proxy",
		"ALL_PROXY", "all_proxy", "All_Proxy",
		"NO_PROXY", "no_proxy",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:3128")

	const target = "https://example.test/live.m3u8"
	if got := staticSystemProxyForURL(target); got != "http://127.0.0.1:3128" {
		t.Fatalf("static system proxy = %q, want the HTTPS_PROXY value", got)
	}
	t.Setenv("NO_PROXY", "example.test")
	if got := staticSystemProxyForURL(target); got != "" {
		t.Fatalf("static system proxy = %q, want NO_PROXY to bypass it", got)
	}
	t.Setenv("NO_PROXY", "")

	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settings.useSystemHTTPProxy = true
	ch := model.Channel{model.KeyName: "News", model.KeyURL: target}
	a.player.channel = ch
	a.player.playlist = []model.Channel{ch}
	a.player.sessionActive = true
	a.dlnaCtrl = dlna.NewController(nil)
	// A dispatcher exists, but nothing may reach the cast worker.
	a.dispatchFn = func(func()) {}

	a.castToDLNADeviceAsync(dlna.Device{ID: "tv", FriendlyName: "Living Room TV"})

	if a.player.dlnaStatus.State == dlna.CastPreparing || a.player.dlnaCastReqID != 0 {
		t.Fatalf("direct cast entered async preparation instead of refusing synchronously: state=%q req=%d",
			a.player.dlnaStatus.State, a.player.dlnaCastReqID)
	}
	if !strings.Contains(a.player.dlnaStatus.Error, "当前频道需要经代理访问") {
		t.Fatalf("direct cast with a static system proxy was not refused with the relay notice: %q", a.player.dlnaStatus.Error)
	}
}

// TestPlayerBughuntCastMountUnknownDurationHasNoUntrackedRead pins that
// mounting the player while casting the current video with both local and
// renderer durations still unknown (and the Cast modal closed) never triggers
// an untracked signal read via activeDLNACastSeekWindow -> effectivePlayerDuration.
func TestPlayerBughuntCastMountUnknownDurationHasNoUntrackedRead(t *testing.T) {
	a := newTestAppWithStore(t)
	t.Cleanup(a.clearPlayerExtra)
	const streamURL = "http://127.0.0.1/vod.mp4"
	ch := model.Channel{
		model.KeyName:      "Cast Unknown Dur",
		model.KeyURL:       streamURL,
		model.KeyMediaMode: "vod",
	}
	ch.EnsureKey()
	a.settings.language = "简体中文"
	a.player.channel = ch
	a.player.playlist = []model.Channel{ch}
	a.player.sessionActive = true
	a.player.loadReqID = 1
	a.player.videoReqID = 1
	a.player.video = newDummyVideoPlayer(t)
	a.player.dlnaModalOpen = false
	a.player.dlnaStatus = dlna.CastStatus{
		State:      dlna.CastCasting,
		DeviceName: "Living Room TV",
		StreamURL:  streamURL,
	}
	a.dlnaCastSeek = dlnaCastSeekState{
		session:   1,
		ctrlID:    1,
		finite:    true,
		duration:  0,
		sourceURL: streamURL,
		trackURI:  streamURL,
		trackGen:  1,
	}

	tt := newUITester(t, func() { a.playerView(nil) }, 960, 620)
	tt.Frame()
	if errs := tt.Untracked(); len(errs) > 0 {
		t.Fatalf("mounting player while casting with unknown durations reported untracked reads: %v", errs)
	}
}
