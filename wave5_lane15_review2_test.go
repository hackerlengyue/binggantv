package main

// Wave-5 Lane W5-15 Codex Review #2 regressions: one test per finding, each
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

// P2 #1a: a VOD probe callback delivered after the bounded hold must clear the
// deferred seek instead of forwarding it to the backend.
func TestWave5Lane15Review2ExpiredSeekLateProbeCallbackDoesNotReachBackend(t *testing.T) {
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-gate
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg0.ts\n#EXT-X-ENDLIST\n")
	}))
	defer srv.Close()

	a := &app{settings: defaultUISettings()}
	a.appCtx, a.appCancel = context.WithCancel(context.Background())
	defer a.appCancel()

	fake := newFakeNativePlayerSurface("w5-15-review2-late-probe")
	a.player.loadReqID = 1
	a.player.nativeSurf = fake
	a.player.nativeActive = true
	a.player.nativeSnap = player.BackendSnapshot{State: "paused", DurationSec: 120}
	a.player.pendingSeek = &playbackSeek{
		target:     30 * time.Second,
		needsApply: true,
		deferredAt: time.Now().Add(-nativeHLSProbeSeekHoldTimeout - time.Second),
	}

	probeDone := make(chan struct{})
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) {
		fn()
		select {
		case <-probeDone:
		default:
			close(probeDone)
		}
	}})
	a.startNativeHLSProbe(a.playerExtra(), fake, 1, nativeHLSProbe{client: srv.Client(), url: srv.URL + "/vod.m3u8"})
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the HLS probe request")
	}
	close(gate)
	select {
	case <-probeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the late VOD probe callback")
	}

	if got := round70FakeSeek(fake); got != 0 {
		t.Fatalf("expired deferred seek reached the backend: %v", got)
	}
	if a.player.pendingSeek != nil {
		t.Fatalf("expired deferred seek survived the late probe callback: %+v", a.player.pendingSeek)
	}
}

// P2 #1b: an expired probe-deferred seek must not be applied just because the
// engine already reported a cached duration while the probe is still checking.
func TestWave5Lane15Review2ExpiredSeekWithCachedDurationDoesNotReachBackend(t *testing.T) {
	a, fake, _ := round70TestApp(t, player.BackendSnapshot{State: "paused", DurationSec: 120})
	ex := a.playerExtra()
	ex.nativeHLS = nativeHLSChecking

	expired := &playbackSeek{
		target:     30 * time.Second,
		duration:   120 * time.Second,
		needsApply: true,
		deferredAt: time.Now().Add(-nativeHLSProbeSeekHoldTimeout - time.Second),
	}
	a.player.pendingSeek = expired
	a.applyPlayerSeek(expired, 120*time.Second)
	if got := round70FakeSeek(fake); got != 0 {
		t.Fatalf("expired seek with a cached duration reached the backend: %v", got)
	}
	if a.player.pendingSeek != nil {
		t.Fatalf("expired seek with a cached duration was not cleared: %+v", a.player.pendingSeek)
	}

	// A seek still inside its hold window keeps waiting for the probe even
	// though the cached duration would otherwise allow an immediate seek.
	fresh := &playbackSeek{
		target:     40 * time.Second,
		duration:   120 * time.Second,
		needsApply: true,
		deferredAt: time.Now(),
	}
	a.player.pendingSeek = fresh
	a.applyPlayerSeek(fresh, 120*time.Second)
	if got := round70FakeSeek(fake); got != 0 {
		t.Fatalf("seek forwarded before the probe hold deadline: %v", got)
	}
	if a.player.pendingSeek != fresh || !fresh.needsApply {
		t.Fatalf("in-window deferred seek was not kept: %+v", a.player.pendingSeek)
	}
}

// P2 #1c: while paused, the frame clock must arm a wakeup for the probe hold
// deadline so an expired deferred seek clears on time without further input.
func TestWave5Lane15Review2PausedProbeSeekDeadlineSchedulesWakeup(t *testing.T) {
	a := splitNativeTestApp(t)
	fake := newFakeNativePlayerSurface("w5-15-review2-paused-deadline")
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })
	ch := model.Channel{model.KeyName: "Probe Pending", model.KeyURL: "https://example.test/probe-pending.m3u8"}
	// Open paused: a playing native backend repaints once a second for its speed
	// sample, which would mask a missing deadline wakeup.
	a.openPlayerChannelBuiltin("", ch, nil, nil, 0, false, nil, false, playerStartPoint{})
	// Keep the backend paused with no duration and the probe still checking, so
	// no other frame-clock animation keeps repainting the view.
	a.player.nativeSnap = player.BackendSnapshot{State: "paused"}
	a.playerExtra().nativeHLS = nativeHLSChecking
	seek := &playbackSeek{target: 30 * time.Second, needsApply: true, deferredAt: time.Now()}
	a.player.pendingSeek = seek

	tt := ui.NewTester(func(c *ui.Context) {
		a.playerView(c, nil)
	}, 960, 560)

	// Halfway through the hold the seek must still be pending.
	tt.Advance(nativeHLSProbeSeekHoldTimeout / 2)
	if a.player.pendingSeek != seek {
		t.Fatalf("deferred seek cleared before its hold deadline: %+v", a.player.pendingSeek)
	}
	if got := round70FakeSeek(fake); got != 0 {
		t.Fatalf("deferred seek reached the backend before its deadline: %v", got)
	}

	// The deadline wakeup must run a frame and clear the seek even while paused.
	tt.Advance(nativeHLSProbeSeekHoldTimeout)
	if a.player.pendingSeek != nil {
		t.Fatalf("paused frame clock did not clear the expired deferred seek: %+v", a.player.pendingSeek)
	}
	if got := round70FakeSeek(fake); got != 0 {
		t.Fatalf("paused deadline wakeup forwarded the expired seek: %v", got)
	}
}

// review2DLNATestApp builds a cast app whose dispatch queue the test drains
// explicitly, so a completion callback can be held across a newer request.
func review2DLNATestApp(t *testing.T) (*app, *dlna.Controller, dlna.Device, chan func()) {
	t.Helper()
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
	surf := newFakeNativePlayerSurface("w5-15-review2-dlna")
	a.player.nativeSurf, a.player.nativeActive = surf, true
	dev := dlna.Device{ID: "tv-1", FriendlyName: "TV", AVTransportURL: "http://192.0.2.10/avt"}
	return a, ctrl, dev, jobs
}

func review2RunJob(t *testing.T, jobs chan func()) {
	t.Helper()
	select {
	case fn := <-jobs:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the DLNA cast worker")
	}
}

// P2 #2: cancelling a replacement cast before Controller.Cast must not make an
// active live cast seekable through the local VOD's duration.
func TestWave5Lane15Review2CanceledReplacementKeepsLiveCastWindow(t *testing.T) {
	a, _, dev, jobs := review2DLNATestApp(t)

	// First cast: a live stream that actually activates.
	a.player.nativeSnap = player.BackendSnapshot{State: "playing"}
	a.castToDLNADeviceAsync(dev)
	review2RunJob(t, jobs)
	ex := a.playerExtra()
	if a.player.dlnaStatus.State != dlna.CastCasting || ex.dlnaCastFinite || ex.dlnaCastDuration != 0 || ex.dlnaCastSession == 0 {
		t.Fatalf("live cast did not commit its non-seekable timeline: status=%+v meta=%v/%v/%v",
			a.player.dlnaStatus, ex.dlnaCastFinite, ex.dlnaCastDuration, ex.dlnaCastSession)
	}
	liveSession := ex.dlnaCastSession

	// Open a ten-minute VOD locally, then request a replacement and cancel it
	// before it reaches the controller.
	a.player.channel = model.Channel{model.KeyName: "Local VOD", model.KeyURL: "https://example.test/local-vod.mp4"}
	a.player.playlist = []model.Channel{a.player.channel}
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 600, PositionSec: 60}
	a.testBeforeDLNACast = func(uint64) {
		a.player.dlnaCastCancel()
	}
	a.castToDLNADeviceAsync(dev)
	review2RunJob(t, jobs)

	if ex.dlnaCastSession != liveSession || ex.dlnaCastFinite || ex.dlnaCastDuration != 0 {
		t.Fatalf("cancelled replacement overwrote the active live cast timeline: session=%d want %d finite=%v dur=%v",
			ex.dlnaCastSession, liveSession, ex.dlnaCastFinite, ex.dlnaCastDuration)
	}
	if seekable, dur := a.activeDLNACastSeekWindow(true, 10*time.Minute); seekable || dur != 0 {
		t.Fatalf("live cast seek window after cancelled replacement = (%v, %v), want (false, 0)", seekable, dur)
	}
}

// P2 #3: a newer request that is started and canceled while an earlier cast's
// completion callback is held must not discard that cast's timeline.
func TestWave5Lane15Review2HeldActivationSurvivesCanceledReplacement(t *testing.T) {
	a, ctrl, dev, jobs := review2DLNATestApp(t)
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 7200, PositionSec: 300}

	// First cast: a two-hour movie that activates on the controller, but whose
	// completion callback stays queued.
	a.castToDLNADeviceAsync(dev)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if ctrl.Status().State == dlna.CastCasting && len(jobs) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("first cast did not activate: status=%+v jobs=%d", ctrl.Status(), len(jobs))
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Start a ten-minute replacement and cancel it before Controller.Cast.
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 600, PositionSec: 60}
	a.testBeforeDLNACast = func(uint64) {
		a.player.dlnaCastCancel()
	}
	a.castToDLNADeviceAsync(dev)
	for len(jobs) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("cancelled replacement did not finish: jobs=%d", len(jobs))
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Deliver the held first completion and the replacement's cancel in order.
	review2RunJob(t, jobs)
	review2RunJob(t, jobs)

	ex := a.playerExtra()
	if a.player.dlnaStatus.State != dlna.CastCasting || ex.dlnaCastDuration != 2*time.Hour || !ex.dlnaCastFinite {
		t.Fatalf("held activation lost its timeline: status=%+v meta=%v/%v/%v",
			a.player.dlnaStatus, ex.dlnaCastFinite, ex.dlnaCastDuration, ex.dlnaCastSession)
	}
	if seekable, dur := a.activeDLNACastSeekWindow(true, 10*time.Minute); !seekable || dur != 2*time.Hour {
		t.Fatalf("seek window after held activation = (%v, %v), want (true, 2h)", seekable, dur)
	}
}

// P3 #4: the first open of a distinct channel sharing the stream URL must not
// claim a jar registered for another channel.
func TestWave5Lane15Review2HandoffJarBoundToRegisteredChannel(t *testing.T) {
	a := splitNativeTestApp(t)
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		return newFakeNativePlayerSurface("w5-15-review2-handoff"), nil
	})
	const streamURL = "https://example.test/shared-stream.m3u8"
	chA := model.Channel{model.KeyName: "Channel A", model.KeyURL: streamURL}
	chB := model.Channel{model.KeyName: "Channel B", model.KeyURL: streamURL}
	playlist := []model.Channel{chA, chB}
	open := func(ch model.Channel) {
		a.openPlayerChannelBuiltin("", ch, playlist, nil, 0, true, nil, false, playerStartPoint{})
	}

	// The handoff registers its fresh jar for A; B opens before A claims it.
	jar := newBrowserPlaybackCookieJar(nil)
	a.registerBrowserHandoffCookies(chA, jar)
	open(chB)
	if a.playerExtra().browserCookies != nil || a.browserHandoffCookieJarFor(chB) != nil {
		t.Fatal("a distinct channel sharing the stream URL inherited the handoff jar")
	}
	if got := a.playerExtra().browserCookieIdentity; got != "" {
		t.Fatalf("rejected open kept the handoff identity binding %q", got)
	}

	// The registered channel still receives its own fresh jar.
	jar2 := newBrowserPlaybackCookieJar(nil)
	a.registerBrowserHandoffCookies(chA, jar2)
	open(chA)
	if a.browserHandoffCookieJarFor(chA) != jar2 {
		t.Fatal("the registered channel dropped its own fresh handoff jar")
	}
	if got := a.playerExtra().browserCookieIdentity; got != browserHandoffChannelIdentity(chA) {
		t.Fatalf("jar bound to identity %q, want channel A", got)
	}

	// The production handoff path (a legacy registration immediately followed
	// by openChannelInPlayerFromConfig) binds the jar to the handoff's own open.
	jar3 := newBrowserPlaybackCookieJar(nil)
	a.setBrowserHandoffCookies(chA, jar3)
	a.openChannelInPlayerFromConfig("", chA, []model.Channel{chA}, 0)
	if a.browserHandoffCookieJarFor(chA) != jar3 {
		t.Fatal("the handoff's own open dropped its freshly registered jar")
	}
}
