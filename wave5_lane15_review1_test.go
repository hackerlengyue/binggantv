package main

// Wave-5 Lane W5-15 Codex Review #1 regressions: one test per finding, each
// driving the production entry point that used to fail.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/dlna"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

// P2 #1: a zero-duration paused snapshot must not discard a seek that was
// queued while the initial HLS VOD probe was only scheduled. Once the probe
// confirms VOD the backend must receive the seek.
func TestWave5Lane15Review1DeferredSeekSurvivesZeroDurationProbeSnapshot(t *testing.T) {
	gate := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-gate
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg0.ts\n#EXT-X-ENDLIST\n")
	}))
	defer srv.Close()

	a := &app{settings: defaultUISettings()}
	a.appCtx, a.appCancel = context.WithCancel(context.Background())
	defer a.appCancel()

	fake := newFakeNativePlayerSurface("w5-15-review1-probe")
	a.player.loadReqID = 1
	a.player.nativeSurf = fake
	a.player.nativeActive = true
	// The engine opened paused and has not reported any duration yet, so
	// maybeProbeNativeHLS has only queued the probe.
	a.player.nativeSnap = player.BackendSnapshot{State: "paused"}
	a.playerExtra().nativeHLSProbe = &nativeHLSProbe{client: srv.Client(), url: srv.URL + "/vod.m3u8"}

	a.seekPlayerTo(30*time.Second, 0)
	if seek := a.player.pendingSeek; seek == nil || !seek.needsApply || seek.target != 30*time.Second {
		t.Fatalf("zero-duration paused snapshot discarded the deferred seek: %+v", seek)
	}
	if got := round70FakeSeek(fake); got != 0 {
		t.Fatalf("seek forwarded before HLS classification: %v", got)
	}

	// The duration arrives and starts the probe. This paused snapshot is ready,
	// so applyPlayerSeek runs again; it must keep deferring while the probe runs.
	probeDone := make(chan struct{})
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) {
		fn()
		select {
		case <-probeDone:
		default:
			close(probeDone)
		}
	}})
	a.applyNativeSnapshot(fake, 1, player.BackendSnapshot{State: "paused", DurationSec: 120})
	if seek := a.player.pendingSeek; seek == nil || !seek.needsApply {
		t.Fatalf("duration-bearing snapshot discarded the seek while the probe was pending: %+v", seek)
	}
	if got := round70FakeSeek(fake); got != 0 {
		t.Fatalf("seek forwarded while the probe was still running: %v", got)
	}

	close(gate)
	select {
	case <-probeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the gated HLS VOD probe")
	}
	if got := round70FakeSeek(fake); got != 30 {
		t.Fatalf("backend seek after VOD classification = %v, want 30", got)
	}

	// A probe that never starts must still release the seek at the bounded
	// deadline instead of pinning the seekbar forever — both when the frame
	// clock observes it and when another apply runs.
	stale := func() {
		a.player.pendingSeek = &playbackSeek{target: 40 * time.Second, needsApply: true, deferredAt: time.Now().Add(-nativeHLSProbeSeekHoldTimeout - time.Second)}
		a.playerExtra().nativeHLSProbe = &nativeHLSProbe{}
		a.player.nativeSnap = player.BackendSnapshot{State: "paused"}
	}
	stale()
	if pos := a.currentPlayerPositionAt(time.Now()); pos != 0 || a.player.pendingSeek != nil {
		t.Fatalf("frame clock kept a probe-held seek past its deadline: pos=%v pending=%+v", pos, a.player.pendingSeek)
	}
	stale()
	a.applyPlayerSeek(a.player.pendingSeek, 0)
	if a.player.pendingSeek != nil {
		t.Fatalf("seek outlived the HLS probe hold deadline: %+v", a.player.pendingSeek)
	}
}

// P2 #2: near-end catch-up advancement must read the backend playhead and wait
// for an unresolved seek, not trust the optimistic UI seek target.
func TestWave5Lane15Review1CatchupNearEndUsesBackendPlayhead(t *testing.T) {
	t.Run("native", func(t *testing.T) {
		a, _ := wave5Lane15CatchupApp(t)
		surf := newFakeNativePlayerSurface("w5-15-review1-native")
		a.player.nativeSurf, a.player.nativeActive = surf, true
		a.player.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 120, PositionSec: 10}
		a.player.lookback = wave5Lane15CatchupSession(time.Now(), true)
		before := a.player.loadReqID
		// The user seeks from 10 s to 115 s; the UI target is already near the
		// media edge while the backend still reports 10 s.
		a.player.pendingSeek = &playbackSeek{target: 115 * time.Second, duration: 120 * time.Second, from: 10 * time.Second, appliedAt: time.Now()}

		ui.NewTester(func(c *ui.Context) {
			pos := a.currentPlayerPositionAt(time.Now())
			if pos != 115*time.Second {
				t.Fatalf("fixture UI position = %v, want the optimistic 115s", pos)
			}
			a.updateNativePlaybackWatchdogs(c, a.playerExtra(), pos)
			if got := a.player.lookback; got == nil || got.ProgramTitle != "Current" {
				t.Fatalf("near-end advance fired on the optimistic seek target: %+v", got)
			}
			if a.player.loadReqID != before {
				t.Fatalf("near-end advance restarted playback before the seek resolved: reqID=%d (before %d)", a.player.loadReqID, before)
			}
		}, 800, 600)

		// The backend reached the edge and the seek resolved: advance now.
		a.player.pendingSeek = nil
		a.player.nativeSnap.PositionSec = 116
		ui.NewTester(func(c *ui.Context) {
			a.updateNativePlaybackWatchdogs(c, a.playerExtra(), 116*time.Second)
			if got := a.player.lookback; got == nil || got.ProgramTitle != "Next" {
				t.Fatalf("resolved near-end playhead did not advance the queue: %+v", got)
			}
			if a.player.loadReqID == before {
				t.Fatal("resolved near-end playhead did not restart playback")
			}
		}, 800, 600)
	})

	t.Run("relay", func(t *testing.T) {
		a, _ := wave5Lane15CatchupApp(t)
		vp, err := ui.NewVideoPlayer(&wave5Lane15ShortVideoDecoder{})
		if err != nil {
			t.Fatalf("NewVideoPlayer: %v", err)
		}
		t.Cleanup(vp.Close)
		before := a.player.loadReqID
		a.attachVideoPlayer(vp, nil, &player.Session{}, nil, a.activePlayerURL(), "", nil, "", false, false, before)
		a.player.lookback = wave5Lane15CatchupSession(time.Now(), true)
		// The decoder still reports 0 s while the UI target sits at 7 s of the
		// 8 s recording (inside the 15 s near-end window).
		a.player.pendingSeek = &playbackSeek{target: 7 * time.Second, duration: 8 * time.Second, from: 0, appliedAt: time.Now()}

		ui.NewTester(func(c *ui.Context) {
			a.playerView(c, nil)
			if got := a.player.lookback; got == nil || got.ProgramTitle != "Current" {
				t.Fatalf("relay near-end advance fired on the optimistic seek target: %+v", got)
			}
			if a.player.loadReqID != before {
				t.Fatalf("relay near-end advance restarted playback before the seek resolved: reqID=%d (before %d)", a.player.loadReqID, before)
			}
		}, 960, 560)

		a.player.pendingSeek = nil
		ui.NewTester(func(c *ui.Context) {
			a.playerView(c, nil)
			if got := a.player.lookback; got == nil || got.ProgramTitle != "Next" {
				t.Fatalf("relay near-end playhead did not advance the queue: %+v", got)
			}
			if a.player.loadReqID == before {
				t.Fatal("relay near-end playhead did not restart playback")
			}
		}, 960, 560)
	})
}

// P2 #3: a failing route that keeps reporting the same non-zero playhead must
// not refill the route/playlist failover budgets on every attach and cycle.
func TestWave5Lane15Review1StaticPlayheadDoesNotRefillFailoverBudget(t *testing.T) {
	channel := model.Channel{model.KeyName: "Static", model.KeyURL: "https://example.test/route-0.m3u8"}
	channel.SetSubChannels([]model.Channel{
		{model.KeyName: "Static", model.KeyURL: "https://example.test/route-1.m3u8"},
	})
	staticPlaying := player.BackendSnapshot{State: "playing", DurationSec: 600, PositionSec: 100}
	failed := player.BackendSnapshot{State: "failed", Error: "HTTP error 404", HTTPStatus: 404}

	a := splitNativeTestApp(t)
	fake := newFakeNativePlayerSurface("w5-15-review1-static")
	fake.mu.Lock()
	fake.snapshot = staticPlaying
	fake.mu.Unlock()
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })
	a.openPlayerChannelBuiltin("", channel, nil, nil, 0, true, nil, false, playerStartPoint{})
	if !a.hasNativePlayer() {
		t.Fatalf("fixture route 0 has no native player: %q", a.player.loadErr)
	}

	update := func(snap player.BackendSnapshot) {
		t.Helper()
		if !a.hasNativePlayer() {
			t.Fatalf("route %d has no native player: %q", a.player.activeRoute, a.player.loadErr)
		}
		a.applyNativeSnapshot(a.player.nativeSurf, a.player.loadReqID, snap)
	}
	for range 3 {
		update(staticPlaying)
	}
	update(failed)
	if a.player.activeRoute != 1 || a.playerExtra().routeFailoverHops != 1 {
		t.Fatalf("first failing static route did not consume exactly one hop: route=%d hops=%d",
			a.player.activeRoute, a.playerExtra().routeFailoverHops)
	}
	for range 3 {
		update(staticPlaying)
	}
	update(failed)
	if a.player.playing || a.player.loadErr == "" {
		t.Fatalf("static-playhead routes cycled instead of stopping: playing=%v err=%q route=%d hops=%d",
			a.player.playing, a.player.loadErr, a.player.activeRoute, a.playerExtra().routeFailoverHops)
	}
}

// P2 #4: cancelling a replacement DLNA cast before the controller activates it
// must leave the still-playing cast's seek metadata untouched.
func TestWave5Lane15Review1ReplacementCastKeepsActiveSeekMetadata(t *testing.T) {
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: http.NoBody}, nil
	})
	ctrl := dlna.NewController(dlna.NewClient(&http.Client{Transport: transport}))
	ctrl.SetPollInterval(time.Hour)
	t.Cleanup(ctrl.Close)

	jobs := make(chan func(), 8)
	a := &app{dlnaCtrl: ctrl, dispatchFn: func(fn func()) { jobs <- fn }}
	a.settings.language = "简体中文"
	a.player.sessionActive = true
	a.player.playing = true
	a.player.channel = model.Channel{model.KeyName: "Movie", model.KeyURL: "https://example.test/movie.mp4"}
	a.player.playlist = []model.Channel{a.player.channel}
	surf := newFakeNativePlayerSurface("w5-15-review1-dlna")
	a.player.nativeSurf, a.player.nativeActive = surf, true
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 7200, PositionSec: 300}

	dev := dlna.Device{ID: "tv-1", FriendlyName: "TV", AVTransportURL: "http://192.0.2.10/avt"}
	runJob := func() {
		t.Helper()
		select {
		case fn := <-jobs:
			fn()
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for the DLNA cast worker")
		}
	}

	// First cast: a two-hour movie that actually activates.
	a.castToDLNADeviceAsync(dev)
	runJob()
	ex := a.playerExtra()
	if a.player.dlnaStatus.State != dlna.CastCasting || ex.dlnaCastDuration != 2*time.Hour || !ex.dlnaCastFinite {
		t.Fatalf("first cast did not commit its timeline: status=%+v meta=%v/%v/%v",
			a.player.dlnaStatus, ex.dlnaCastFinite, ex.dlnaCastDuration, ex.dlnaCastSession)
	}
	firstSession := ex.dlnaCastSession
	firstSeekPos := a.player.dlnaSeekPos
	if firstSeekPos <= 0 || firstSeekPos >= 1 {
		t.Fatalf("first cast position = %v, want a mid-movie ratio", firstSeekPos)
	}

	// Request a ten-minute replacement, then cancel it before ctrl.Cast runs.
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 600, PositionSec: 60}
	a.testBeforeDLNACast = func(uint64) {
		a.player.dlnaCastCancel()
	}
	a.castToDLNADeviceAsync(dev)
	runJob()

	if ex.dlnaCastSession != firstSession || ex.dlnaCastDuration != 2*time.Hour || !ex.dlnaCastFinite {
		t.Fatalf("cancelled replacement overwrote the active cast timeline: session=%d want %d dur=%v finite=%v",
			ex.dlnaCastSession, firstSession, ex.dlnaCastDuration, ex.dlnaCastFinite)
	}
	if a.player.dlnaSeekPos != firstSeekPos {
		t.Fatalf("cancelled replacement moved the active cast slider: %v want %v", a.player.dlnaSeekPos, firstSeekPos)
	}
	seekable, dur := a.activeDLNACastSeekWindow(false, 0)
	if !seekable || dur != 2*time.Hour {
		t.Fatalf("seek window after cancelled replacement = (%v, %v), want (true, 2h)", seekable, dur)
	}
}

// P3 #5: the browser handoff cookie jar is bound to its channel identity and
// playback session. A distinct channel sharing the stream URL never inherits
// it, and a jar claimed by an earlier open never follows a later one.
func TestWave5Lane15Review1HandoffJarBoundToChannelAndSession(t *testing.T) {
	a := splitNativeTestApp(t)
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		return newFakeNativePlayerSurface("w5-15-review1-handoff"), nil
	})
	const streamURL = "https://example.test/shared-stream.m3u8"
	chA := model.Channel{model.KeyName: "Channel A", model.KeyURL: streamURL}
	chB := model.Channel{model.KeyName: "Channel B", model.KeyURL: streamURL}
	playlist := []model.Channel{chA, chB}
	open := func(ch model.Channel) {
		a.openPlayerChannelBuiltin("", ch, playlist, nil, 0, true, nil, false, playerStartPoint{})
	}

	// The handoff registers its jar and then opens the same channel.
	open(chA)
	jar := newBrowserPlaybackCookieJar(nil)
	a.setBrowserHandoffCookies(chA, jar)
	open(chA)
	if a.browserHandoffCookieJarFor(chA) != jar {
		t.Fatal("the handoff's own open dropped its jar")
	}

	// The leak repro: a distinct channel key sharing the exact stream URL must
	// not inherit it.
	a.switchPlayerChannel(1, false)
	if a.player.channel.Name() != "Channel B" {
		t.Fatalf("switch landed on %q, want Channel B", a.player.channel.Name())
	}
	if a.playerExtra().browserCookies != nil || a.browserHandoffCookieJarFor(chB) != nil {
		t.Fatal("a distinct channel sharing the stream URL inherited the handoff jar")
	}
	if got := a.playerExtra().browserCookieIdentity; got != "" {
		t.Fatalf("channel change kept the handoff identity binding %q", got)
	}

	// A jar already claimed by one open cannot follow a direct re-open of
	// another channel (the playback session changed).
	jar2 := newBrowserPlaybackCookieJar(nil)
	a.setBrowserHandoffCookies(chA, jar2)
	open(chA)
	if a.browserHandoffCookieJarFor(chA) != jar2 {
		t.Fatal("the handoff's re-open dropped its fresh jar")
	}
	if got := a.playerExtra().browserCookieIdentity; got != browserHandoffChannelIdentity(chA) {
		t.Fatalf("jar bound to identity %q, want channel A", got)
	}
	open(chB)
	if a.playerExtra().browserCookies != nil {
		t.Fatal("a direct open inherited a jar claimed by the previous playback session")
	}
}

// P3 #6: a same-media restart keeps the finite classification the backend
// established, so an unmarked network VOD keeps its 1.5x rate; a different item
// or confirmed live media still resets to 1x.
func TestWave5Lane15Review1SameMediaRestartKeepsPlaybackRate(t *testing.T) {
	a := splitNativeTestApp(t)
	fake := newFakeNativePlayerSurface("w5-15-review1-rate")
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })
	ch := model.Channel{model.KeyName: "Unmarked VOD", model.KeyURL: "https://example.test/movie"}
	a.openPlayerChannelBuiltin("", ch, nil, nil, 0, true, nil, false, playerStartPoint{})
	// The engine reports a finite duration for a channel with no VOD marker.
	a.applyNativeSnapshot(a.player.nativeSurf, a.player.loadReqID, player.BackendSnapshot{
		State: "playing", DurationSec: 600, PositionSec: 30,
	})

	a.player.rateIdx = 4 // 1.5x
	a.restartPlayerPlayback()
	if a.player.rateIdx != 4 {
		t.Fatalf("same-media restart reset the rate: rateIdx=%d, want 4 (1.5x)", a.player.rateIdx)
	}

	// Confirmed live media has no finite classification to carry.
	a.playerExtra().nativeHLS = nativeHLSLive
	a.player.rateIdx = 4
	a.restartPlayerPlayback()
	if a.player.rateIdx != playerDefaultRateIdx {
		t.Fatalf("restart of confirmed live media kept rateIdx=%d, want %d", a.player.rateIdx, playerDefaultRateIdx)
	}
}
