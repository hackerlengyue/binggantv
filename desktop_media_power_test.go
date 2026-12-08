package main

import (
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/epg"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

type desktopMediaPowerTestSystem struct {
	set             []mygo.NowPlayingInfo
	cleared         int
	command         func(mygo.MediaCommand, time.Duration)
	suspend         func()
	resume          func()
	network         func(mygo.NetworkStatus)
	unsubscribed    int
	awake           int
	acquired        int
	released        int
	refreshes       int
	resumeDelay     time.Duration
	resumeTimer     func()
	cancelledTimers int
	t               *testing.T
}

func (s *desktopMediaPowerTestSystem) Set(info mygo.NowPlayingInfo) {
	s.set = append(s.set, info)
}

func (s *desktopMediaPowerTestSystem) Clear() { s.cleared++ }

func (s *desktopMediaPowerTestSystem) OnCommand(fn func(mygo.MediaCommand, time.Duration)) func() {
	s.command = fn
	return func() {
		s.command = nil
		s.unsubscribed++
	}
}

func (s *desktopMediaPowerTestSystem) KeepAwake(reason string, display bool) func() {
	if reason != desktopWakeLockReason || !display {
		s.t.Fatalf("KeepAwake(%q, %t)", reason, display)
	}
	s.awake++
	s.acquired++
	return func() {
		s.awake--
		s.released++
	}
}

func (s *desktopMediaPowerTestSystem) OnSuspend(fn func()) func() {
	s.suspend = fn
	return func() {
		s.suspend = nil
		s.unsubscribed++
	}
}

func (s *desktopMediaPowerTestSystem) OnResume(fn func()) func() {
	s.resume = fn
	return func() {
		s.resume = nil
		s.unsubscribed++
	}
}

func (s *desktopMediaPowerTestSystem) Status() mygo.NetworkStatus {
	return mygo.NetworkStatus{Online: true}
}

func (s *desktopMediaPowerTestSystem) OnChanged(fn func(mygo.NetworkStatus)) func() {
	s.network = fn
	return func() {
		s.network = nil
		s.unsubscribed++
	}
}

func (s *desktopMediaPowerTestSystem) hooks() desktopMediaPowerHooks {
	return desktopMediaPowerHooks{
		nowPlaying: s,
		power:      s,
		network:    s,
		refreshNetwork: func() {
			s.refreshes++
		},
		afterFunc: func(delay time.Duration, fn func()) func() {
			s.resumeDelay = delay
			s.resumeTimer = fn
			return func() {
				s.resumeTimer = nil
				s.cancelledTimers++
			}
		},
	}
}

func (s *desktopMediaPowerTestSystem) latest() mygo.NowPlayingInfo {
	s.t.Helper()
	if len(s.set) == 0 {
		s.t.Fatal("no Now Playing update")
	}
	return s.set[len(s.set)-1]
}

func newDesktopMediaPowerTestApp(t *testing.T) (*app, *desktopMediaPowerTestSystem) {
	t.Helper()
	a := &app{
		disableVideoOpen: true,
		settings:         uiSettings{language: "简体中文"},
		configs:          []*model.Config{{ID: "source", Title: "Test Playlist"}},
	}
	a.player.rateIdx = 2
	system := &desktopMediaPowerTestSystem{t: t}
	t.Cleanup(a.initDesktopMediaAndPowerWithHooks(system.hooks(), func(fn func()) { fn() }))
	return a, system
}

func openDesktopMediaPowerTestChannel(a *app, autoplay bool) {
	channels := []model.Channel{
		{model.KeyName: "First", model.KeyGroupTitle: "News", model.KeyURL: "https://example.test/first.m3u8"},
		{model.KeyName: "Second", model.KeyGroupTitle: "News", model.KeyURL: "https://example.test/second.m3u8"},
	}
	a.openPlayerChannel("source", channels[0], channels, nil, 0, autoplay, nil)
}

func TestDesktopMediaPowerCommands(t *testing.T) {
	a, system := newDesktopMediaPowerTestApp(t)
	openDesktopMediaPowerTestChannel(a, false)

	var pending func()
	a.dispatchUIFn = func(changes uiChange, fn func()) {
		if changes&changePlayerTransport == 0 || pending != nil {
			t.Fatalf("unexpected player dispatch, changes=%b", changes)
		}
		pending = fn
	}
	runCommand := func(cmd mygo.MediaCommand, pos time.Duration) {
		t.Helper()
		system.command(cmd, pos)
		if pending == nil {
			t.Fatalf("media command %v skipped dispatch", cmd)
		}
		run := pending
		pending = nil
		run()
	}

	system.command(mygo.MediaPlay, 0)
	if a.player.playing || pending == nil {
		t.Fatal("media play must wait for the player dispatcher")
	}
	pending()
	pending = nil
	if !a.player.playing {
		t.Fatal("media play did not resume the player")
	}
	runCommand(mygo.MediaPlay, 0)
	if !a.player.playing {
		t.Fatal("a second media play paused the player")
	}
	runCommand(mygo.MediaPause, 0)
	runCommand(mygo.MediaPause, 0)
	if a.player.playing || system.latest().State != mygo.PlaybackPaused {
		t.Fatal("media pause did not leave the player paused")
	}

	a.settings.switchReversal = true
	runCommand(mygo.MediaNext, 0)
	if a.player.playlistIdx != 1 || system.latest().Title != "Second" {
		t.Fatal("media next did not open the second channel")
	}
	runCommand(mygo.MediaPrevious, 0)
	if a.player.playlistIdx != 0 || system.latest().Title != "First" {
		t.Fatal("media previous did not return to the first channel")
	}
	a.player.playlist = a.player.playlist[:1]
	reqID := a.player.loadReqID
	runCommand(mygo.MediaNext, 0)
	runCommand(mygo.MediaPrevious, 0)
	runCommand(mygo.MediaSeek, 35*time.Second)
	if a.player.loadReqID != reqID || a.player.pendingSeek != nil {
		t.Fatal("single-channel navigation or live seeking changed playback")
	}
	a.player.knownDuration = time.Minute
	runCommand(mygo.MediaSeek, 35*time.Second)
	if pos := a.currentPlayerPosition(); pos != 35*time.Second || system.latest().Position != pos {
		t.Fatalf("media seek did not update playback and Now Playing, position=%v", pos)
	}
	runCommand(mygo.MediaSeek, 2*time.Minute)
	if pos := a.currentPlayerPosition(); pos != time.Minute {
		t.Fatalf("media seek did not clamp to duration, position=%v", pos)
	}
	runCommand(mygo.MediaStop, 0)
	if a.player.sessionActive || system.cleared != 1 || system.awake != 0 {
		t.Fatal("media stop did not close the session and release its desktop state")
	}
}

func TestDesktopMediaPowerNowPlaying(t *testing.T) {
	a, system := newDesktopMediaPowerTestApp(t)
	openDesktopMediaPowerTestChannel(a, true)
	info := system.latest()
	wantCommands := mygo.MediaPlay | mygo.MediaPause | mygo.MediaStop | mygo.MediaNext | mygo.MediaPrevious
	if info.Title != "First" || info.Artist != "News" || info.Album != "Test Playlist" ||
		info.Duration != 0 || info.Position != 0 || info.Rate != 1 ||
		info.State != mygo.PlaybackPlaying || info.Commands != wantCommands {
		t.Fatalf("live metadata = %+v", info)
	}
	for range 8 {
		a.syncDesktopNowPlaying()
	}
	if len(system.set) != 1 {
		t.Fatalf("unchanged live info was published %d times", len(system.set))
	}

	now := time.Now()
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{
		{Title: "Current show", Start: now.Add(-time.Minute), Stop: now.Add(time.Minute)},
	}}
	a.syncDesktopNowPlaying()
	if info := system.latest(); info.Artist != "Current show" {
		t.Fatalf("programme title was not published: %+v", info)
	}

	a.player.nativeSurf = newFakeNativePlayerSurface("test")
	a.player.nativeActive = true
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 100, PositionSec: 20}
	a.player.rateIdx = 4
	a.syncDesktopNowPlaying()
	info = system.latest()
	if info.Artist != "News" || info.Duration != 100*time.Second || info.Position != 20*time.Second ||
		info.Rate != 1.5 || info.Commands != wantCommands|mygo.MediaSeek {
		t.Fatalf("finite metadata = %+v", info)
	}
	published := len(system.set)
	a.player.nativeSnap.PositionSec = 23
	a.syncDesktopNowPlaying()
	if len(system.set) != published {
		t.Fatal("ordinary VOD progression sent a redundant Now Playing update")
	}
	a.setPlayerPlaying(false)
	if info := system.latest(); info.Position != 23*time.Second || info.State != mygo.PlaybackPaused {
		t.Fatalf("pause did not publish the current position: %+v", info)
	}
	a.closePlayerSession()
	a.syncDesktopNowPlaying()
	a.shutdownDesktopMediaAndPower()
	if system.cleared != 1 {
		t.Fatalf("closed session cleared Now Playing %d times", system.cleared)
	}
}

func TestDesktopMediaPowerWakeLock(t *testing.T) {
	a, system := newDesktopMediaPowerTestApp(t)
	openDesktopMediaPowerTestChannel(a, true)
	a.syncDesktopDisplayAwake()
	a.syncDesktopDisplayAwake()
	if system.acquired != 1 || system.awake != 1 {
		t.Fatal("playing should acquire one display wake lock")
	}
	a.setPlayerPlaying(false)
	if system.awake != 0 {
		t.Fatal("pausing did not release the wake lock")
	}
	a.setPlayerPlaying(true)
	a.enterTerminalPlaybackFailure("offline")
	if system.awake != 0 || system.latest().State != mygo.PlaybackStopped {
		t.Fatal("playback failure did not release the lock and report stopped")
	}
	openDesktopMediaPowerTestChannel(a, true)
	a.closePlayerSession()
	if system.awake != 0 {
		t.Fatal("closing did not release the wake lock")
	}

	openDesktopMediaPowerTestChannel(a, true)
	queuedCommand := system.command
	a.shutdownDesktopMediaAndPower()
	a.shutdownDesktopMediaAndPower()
	queuedCommand(mygo.MediaPause, 0)
	a.syncDesktopDisplayAwake()
	if system.awake != 0 || system.acquired != 4 || system.released != system.acquired ||
		system.unsubscribed != 4 || system.cleared != 2 || !a.player.playing {
		t.Fatalf("shutdown got acquired=%d released=%d subscriptions removed=%d clears=%d playing=%t",
			system.acquired, system.released, system.unsubscribed, system.cleared, a.player.playing)
	}
}

func TestDesktopMediaPowerSuspendResume(t *testing.T) {
	t.Run("reconnects live", func(t *testing.T) {
		a, system := newDesktopMediaPowerTestApp(t)
		openDesktopMediaPowerTestChannel(a, true)
		reqID := a.player.loadReqID
		system.suspend()
		system.suspend()
		if a.player.playing || system.awake != 0 || system.latest().State != mygo.PlaybackPaused {
			t.Fatal("suspend did not pause live playback and release the wake lock")
		}
		system.resume()
		if system.resumeTimer == nil || system.resumeDelay != 800*time.Millisecond ||
			a.player.playing || reqID != a.player.loadReqID {
			t.Fatal("resume must wait for the settle delay before reloading")
		}
		system.resumeTimer()
		if !a.player.playing || system.awake != 1 || reqID == a.player.loadReqID {
			t.Fatal("resume did not reconnect live playback")
		}
	})

	t.Run("close cancels queued reconnect", func(t *testing.T) {
		a, system := newDesktopMediaPowerTestApp(t)
		openDesktopMediaPowerTestChannel(a, true)
		system.suspend()
		system.resume()
		fireTimer := system.resumeTimer
		a.closePlayerSession()
		reqID := a.player.loadReqID
		fireTimer()
		if a.player.sessionActive || a.player.loadReqID != reqID || system.awake != 0 || system.cancelledTimers != 1 {
			t.Fatal("a resume timer changed the closed player")
		}
	})

	t.Run("finite and already paused sessions stay paused", func(t *testing.T) {
		a, system := newDesktopMediaPowerTestApp(t)
		openDesktopMediaPowerTestChannel(a, true)
		a.player.knownDuration = time.Minute
		system.suspend()
		system.resume()
		if a.player.playing || system.resumeTimer != nil || system.awake != 0 {
			t.Fatal("finite playback should pause without arming a live reconnect")
		}
		openDesktopMediaPowerTestChannel(a, false)
		system.suspend()
		system.resume()
		if a.player.playing || system.resumeTimer != nil {
			t.Fatal("a user-paused live session should stay paused after wake")
		}
	})
}

func TestDesktopMediaPowerSplitResumeRejectsStaleCallback(t *testing.T) {
	a, system := newDesktopMediaPowerTestApp(t)
	slot := &a.splitState().slots[0]
	t.Cleanup(func() { splitStates.Delete(a) })
	slot.powerPaused = true
	state := a.desktopMediaPower()
	var queued func()
	a.dispatchUIFn = func(changes uiChange, fn func()) {
		if changes != changeSplitTiles || queued != nil {
			t.Fatalf("unexpected split resume dispatch, changes=%b", changes)
		}
		queued = fn
	}

	state.suspend(a)
	state.wake(a)
	system.resumeTimer()
	stale := queued
	queued = nil
	state.suspend(a)
	state.wake(a)
	stale()
	if !slot.powerPaused {
		t.Fatal("stale UI callback reconnected the split tile before the new wake delay")
	}

	system.resumeTimer()
	queued()
	if slot.powerPaused {
		t.Fatal("current UI callback did not resume the split tile")
	}
	a.shutdownDesktopMediaAndPower()
	if system.cancelledTimers != 1 {
		t.Fatalf("cancelled %d timers, want 1", system.cancelledTimers)
	}
}

func TestDesktopMediaPowerNetworkRecovery(t *testing.T) {
	a, system := newDesktopMediaPowerTestApp(t)
	openDesktopMediaPowerTestChannel(a, true)
	reqID := a.player.loadReqID

	system.network(mygo.NetworkStatus{Online: true, Metered: true})
	system.network(mygo.NetworkStatus{})
	system.network(mygo.NetworkStatus{Metered: true})
	if system.refreshes != 1 || a.player.loadReqID != reqID || len(a.pendingToasts) != 1 ||
		a.pendingToasts[0].Title != "网络连接已断开" {
		t.Fatal("offline transition must refresh once and show one notice")
	}

	a.enterTerminalPlaybackFailure("offline")
	reqID = a.player.loadReqID
	system.network(mygo.NetworkStatus{Online: true})
	system.network(mygo.NetworkStatus{Online: true})
	if system.refreshes != 2 || !a.player.playing || a.player.loadErr != "" || a.player.loadReqID != reqID+1 ||
		len(a.pendingToasts) != 2 || a.pendingToasts[1].Title != "网络已恢复" {
		t.Fatal("online transition must refresh once, show a recovery notice and retry the failed live stream")
	}

	system.network(mygo.NetworkStatus{})
	a.player.knownDuration = time.Minute
	a.enterTerminalPlaybackFailure("offline")
	reqID = a.player.loadReqID
	system.network(mygo.NetworkStatus{Online: true})
	if a.player.playing || a.player.loadReqID != reqID {
		t.Fatal("online transition retried finite playback")
	}
}

func TestDesktopMediaPowerNetworkRecoverySkipsPermanentFailures(t *testing.T) {
	tests := []struct {
		name    string
		errMsg  string
		loading bool
	}{
		{name: "HTTP status 401", errMsg: "HTTP status 401"},
		{name: "HTTP status 403", errMsg: "HTTP status 403"},
		{name: "HTTP status 404", errMsg: "HTTP status 404"},
		{name: "HTTP status 410", errMsg: "HTTP status 410"},
		{name: "bare fusion HTTP 403", errMsg: "音轨中继返回 HTTP 403"},
		{name: "bare HTTP 401", errMsg: "HTTP 401"},
		{name: "bare HTTP 404", errMsg: "HTTP 404"},
		{name: "bare HTTP 410", errMsg: "HTTP 410"},
		{name: "unsupported protocol", errMsg: "Playback startup failed: 不支持的流媒体协议或地址格式"},
		{name: "proxy protocol policy", errMsg: "Playback startup failed: 代理设置不支持非 HTTP/HTTPS 协议流（禁止回退直连）"},
		{name: "local origin refusal", errMsg: i18n.T("日本語", remoteLocalPlaybackError)},
		// A stale error on an in-flight load belongs to the load in progress;
		// the offline -> online transition must not disrupt it.
		{name: "in-flight load with stale error", errMsg: "connection reset by peer", loading: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, system := newDesktopMediaPowerTestApp(t)
			openDesktopMediaPowerTestChannel(a, true)
			a.enterTerminalPlaybackFailure(tt.errMsg)
			a.player.loading = tt.loading
			reqID := a.player.loadReqID
			if a.player.playing || a.player.loadErr != tt.errMsg {
				t.Fatalf("setup: playing=%t loadErr=%q", a.player.playing, a.player.loadErr)
			}

			system.network(mygo.NetworkStatus{Online: false})
			system.network(mygo.NetworkStatus{Online: true})

			if a.player.loadReqID != reqID {
				t.Errorf("network recovery retried a permanent failure: loadReqID %d -> %d", reqID, a.player.loadReqID)
			}
			if a.player.playing {
				t.Error("network recovery restarted playback for a permanent failure")
			}
			if a.player.loading != tt.loading {
				t.Errorf("network recovery changed loading from %t to %t", tt.loading, a.player.loading)
			}
			if a.player.loadErr != tt.errMsg {
				t.Errorf("network recovery changed loadErr from %q to %q", tt.errMsg, a.player.loadErr)
			}
		})
	}
}

func TestDesktopMediaPowerNetworkRecoveryRetriesTransientFailures(t *testing.T) {
	for _, errMsg := range []string{
		"EOF",
		"connection reset by peer",
		"i/o timeout",
		"dial tcp: lookup stream.lan: no such host",
		"lookup stream.lan: name or service not known",
		"lookup stream.lan: nodename nor servname provided",
	} {
		t.Run(errMsg, func(t *testing.T) {
			a, system := newDesktopMediaPowerTestApp(t)
			openDesktopMediaPowerTestChannel(a, true)
			a.enterTerminalPlaybackFailure(errMsg)
			reqID := a.player.loadReqID

			system.network(mygo.NetworkStatus{Online: false})
			system.network(mygo.NetworkStatus{Online: true})

			if a.player.loadReqID == reqID {
				t.Fatalf("transient failure %q was not retried on network recovery", errMsg)
			}
			if !a.player.playing || a.player.loadErr != "" {
				t.Fatalf("transient retry left playing=%t loadErr=%q", a.player.playing, a.player.loadErr)
			}
		})
	}
}

func TestDesktopMediaPowerNetworkChangedNilRefreshHook(t *testing.T) {
	a := &app{settings: uiSettings{language: "简体中文"}}
	state := &desktopMediaPowerState{hooks: desktopMediaPowerHooks{}, online: true}
	desktopMediaPowerByApp.Store(a, state)
	t.Cleanup(func() { desktopMediaPowerByApp.Delete(a) })

	state.networkChanged(a, mygo.NetworkStatus{Online: false})
	state.networkChanged(a, mygo.NetworkStatus{Online: true})

	if !state.online || len(a.pendingToasts) != 2 {
		t.Fatalf("nil refresh hook changed recovery behavior: online=%t toasts=%d", state.online, len(a.pendingToasts))
	}
}

func TestDesktopMediaPowerHeadlessAndPreReadyShutdown(t *testing.T) {
	a := &app{}
	cleanup := a.initDesktopMediaAndPower()
	openDesktopMediaPowerTestChannel(a, true)
	a.closePlayerSession()
	cleanup()
	a.shutdownDesktopMediaAndPower()

	var start func()
	system := &desktopMediaPowerTestSystem{t: t}
	cancel := a.initDesktopMediaAndPowerWithHooks(system.hooks(), func(fn func()) { start = fn })
	cancel()
	start()
	if a.desktopMediaPower() != nil || system.command != nil || system.suspend != nil || system.resume != nil || system.network != nil {
		t.Fatal("shutdown before readiness left callbacks registered")
	}
}

// TestDesktopMediaPowerNilAfterFuncHooksWake covers a partially populated hook
// set: without afterFunc the wake path must fall back to a plain time.AfterFunc
// instead of calling a nil function.
func TestDesktopMediaPowerNilAfterFuncHooksWake(t *testing.T) {
	a := &app{
		disableVideoOpen: true,
		settings:         uiSettings{language: "简体中文"},
		configs:          []*model.Config{{ID: "source", Title: "Test Playlist"}},
	}
	a.player.rateIdx = 2
	system := &desktopMediaPowerTestSystem{t: t}
	hooks := system.hooks()
	hooks.afterFunc = nil
	t.Cleanup(a.initDesktopMediaAndPowerWithHooks(hooks, func(fn func()) { fn() }))
	openDesktopMediaPowerTestChannel(a, true)
	a.splitState().slots[0].powerPaused = true
	t.Cleanup(func() { splitStates.Delete(a) })

	// Drive the UI transitions synchronously and keep real timer callbacks off
	// the test goroutine's app state, even if a timer expires before cancellation.
	a.dispatchUIFn = func(uiChange, func()) {}
	state := a.desktopMediaPower()
	state.suspend(a)
	state.wake(a)
	if state.resume == nil || state.resume.cancel == nil {
		t.Fatal("wake with a nil afterFunc hook did not arm the live reconnect")
	}
	if state.splitResume == nil || state.splitResume.cancel == nil {
		t.Fatal("wake with a nil afterFunc hook did not arm the split reconnect")
	}
	state.cancelResume()
	if state.resume != nil || state.splitResume != nil {
		t.Fatal("cancelResume left a reconnect queued")
	}
}

type systemOnlyTestPower struct {
	desktopMediaPowerTestSystem
	allowDisplay bool
	displayAwake int
}

func (s *systemOnlyTestPower) KeepAwake(reason string, display bool) func() {
	s.t.Helper()
	if reason != desktopWakeLockReason && reason != "binggantv DLNA enhanced cast relay" {
		s.t.Fatalf("unexpected wake assertion reason %q", reason)
	}
	if display {
		if !s.allowDisplay || reason != desktopWakeLockReason {
			s.t.Fatalf("KeepAwake(%q) requested display sleep prevention", reason)
		}
		s.displayAwake++
		return func() { s.displayAwake-- }
	}
	s.awake++
	s.acquired++
	return func() {
		s.awake--
		s.released++
	}
}

func TestCastSleepLockUsesSystemAssertion(t *testing.T) {
	a := &app{enableAutoProbes: true}
	system := &systemOnlyTestPower{desktopMediaPowerTestSystem: desktopMediaPowerTestSystem{t: t}}
	hooks := system.hooks()
	hooks.power = system
	t.Cleanup(a.initDesktopMediaAndPowerWithHooks(hooks, func(fn func()) { fn() }))
	a.acquireCastSleepLock(1)
	a.acquireCastSleepLock(2)
	a.releaseCastSleepLockFor(1)
	if system.awake != 1 || system.acquired != 1 {
		t.Fatalf("replacing a cast should retain one assertion, got %+v", system)
	}
	a.releaseCastSleepLock()
	a.releaseCastSleepLock()
	if system.awake != 0 || system.released != 1 || a.castSleepCastReqID != 0 {
		t.Fatal("cast teardown did not release the assertion exactly once")
	}
}

type desktopFiniteRelayDecoder struct{ zeroDurationVODDecoder }

func (*desktopFiniteRelayDecoder) Duration() time.Duration { return time.Hour }

func TestDesktopMediaPowerHiddenRelayPoll(t *testing.T) {
	for _, split := range []bool{false, true} {
		name := "player"
		if split {
			name = "split"
		}
		t.Run(name, func(t *testing.T) {
			a := &app{}
			vp, err := ui.NewVideoPlayer(&desktopFiniteRelayDecoder{})
			if err != nil {
				t.Fatal(err)
			}
			defer vp.Close()
			ch := model.Channel{model.KeyName: "Film", model.KeyURL: "https://example.test/film.m3u8", model.KeyMediaMode: "vod"}
			system := &systemOnlyTestPower{desktopMediaPowerTestSystem: desktopMediaPowerTestSystem{t: t}}
			hooks := system.hooks()
			hooks.power = system
			system.allowDisplay = true
			hide := func() {
				if split {
					a.notifyDesktopSplitWindowHidden(true)
				} else {
					a.notifyDesktopPlayerWindowHidden(true)
				}
			}
			show := func() {
				if split {
					a.notifyDesktopSplitWindowHidden(false)
				} else {
					a.notifyDesktopPlayerWindowHidden(false)
				}
			}
			stop := a.initDesktopMediaAndPowerWithHooks(hooks, func(fn func()) { fn() })
			defer stop()
			if split {
				defer a.closeSplitRuntime()
				a.splitState().slots[0] = splitSlot{channel: &ch, vp: vp, startID: 1, relaySess: &player.Session{}}
			} else {
				a.player.channel, a.player.sessionActive, a.player.playing = ch, true, true
				a.player.loadReqID, a.player.videoReqID, a.player.video = 1, 1, vp
			}
			a.syncDesktopPlaybackState()
			if system.resumeTimer != nil || system.displayAwake != 1 {
				t.Fatal("visible relay should keep the display awake without an off-frame timer")
			}
			hide()
			stale := system.resumeTimer
			if stale == nil || system.resumeDelay != time.Second || system.awake != 1 || system.displayAwake != 0 {
				t.Fatal("hidden relay should arm a one-second timer and keep only the system awake")
			}
			show()
			stale()
			if system.resumeTimer != nil || system.displayAwake != 1 {
				t.Fatal("restore failed to cancel the timer or rejected its replacement")
			}
			hide()
			if split {
				a.splitState().slots[0].zoomPaused = true
			} else {
				a.player.playing = false
			}
			a.syncDesktopPlaybackState()
			if system.resumeTimer != nil || system.awake != 0 {
				t.Fatal("paused relay retained a timer or a wake assertion")
			}
			if split {
				a.splitState().slots[0].zoomPaused = false
			} else {
				a.player.playing = true
			}
			a.syncDesktopPlaybackState()
			tick := system.resumeTimer
			if tick == nil || system.awake != 1 {
				t.Fatal("resuming hidden playback failed to rearm the timer and power assertion")
			}
			vp.Seek(time.Hour)
			if vp.Ended() {
				t.Fatal("fixture should report elapsed duration before the frame observes EOF")
			}
			tick()
			if system.awake != 0 || a.desktopMediaPower().hiddenRelayPoll != nil {
				t.Fatal("off-frame EOF retained the wake assertion or rescheduled the timer")
			}
			if split {
				if !a.splitState().slots[0].relayEnded {
					t.Fatal("split tile did not record EOF")
				}
			} else if got := system.latest().State; got != mygo.PlaybackStopped {
				t.Fatalf("Now Playing state after EOF = %v, want stopped", got)
			}
		})
	}
}

func TestDesktopMediaPowerAppHideAndScreenLockOverrideNativePiP(t *testing.T) {
	a := &app{}
	system := &systemOnlyTestPower{desktopMediaPowerTestSystem: desktopMediaPowerTestSystem{t: t}, allowDisplay: true}
	hooks := system.hooks()
	hooks.power = system
	var appHidden func(bool)
	hooks.onAppHidden = func(fn func(bool)) func() {
		appHidden = fn
		return func() { appHidden = nil }
	}
	stop := a.initDesktopMediaAndPowerWithHooks(hooks, func(fn func()) { fn() })
	defer stop()
	ch := model.Channel{model.KeyName: "Native", model.KeyURL: "https://example.test/stream"}
	a.player.channel, a.player.sessionActive, a.player.playing = ch, true, true
	a.player.nativeActive = true
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", PiPActive: true}
	a.notifyDesktopPlayerWindowHidden(true)
	if system.displayAwake != 1 {
		t.Fatal("visible PiP did not request a display assertion")
	}
	appHidden(true)
	if system.displayAwake != 0 || system.awake != 1 || system.resumeTimer != nil {
		t.Fatal("hiding the app should leave only the system assertion and no relay timer")
	}
	s := a.desktopMediaPower()
	s.lockScreen(a)
	appHidden(false)
	if system.displayAwake != 0 || system.awake != 1 {
		t.Fatal("unhiding the app while locked acquired a display assertion")
	}
	s.unlockScreen(a)
	if system.displayAwake != 1 || system.awake != 0 {
		t.Fatal("unlock did not restore the display assertion for PiP")
	}
	stop()
	if appHidden != nil || system.displayAwake != 0 || system.awake != 0 {
		t.Fatal("shutdown retained an app visibility callback or wake assertion")
	}
}

func TestDesktopMediaPowerSplitHiddenTileWakeAssertion(t *testing.T) {
	a := &app{settings: uiSettings{language: "简体中文"}}
	system := &systemOnlyTestPower{desktopMediaPowerTestSystem: desktopMediaPowerTestSystem{t: t}, allowDisplay: true}
	hooks := system.hooks()
	hooks.power = system
	hooks.splitHidden = func() bool { return false }
	stop := a.initDesktopMediaAndPowerWithHooks(hooks, func(fn func()) { fn() })
	defer stop()

	st := a.splitState()
	st.layoutMode = splitLayout2x1
	st.windowGen = 1
	st.pauseOthersOnZoom = false
	st.activeSlot = 0

	chA := splitZoomVODChannel("VOD A", 1)
	chB := model.Channel{model.KeyName: "Live B", model.KeyURL: "https://example.test/live.m3u8"}
	surfA := newFakeNativePlayerSurface(backendKindAppleplayer)
	surfB := newFakeNativePlayerSurface(backendKindAppleplayer)

	st.slots[0] = splitSlot{
		channel:    &chA,
		startID:    10,
		nativeSurf: surfA,
		nativeHLS:  nativeHLSFinite,
		nativeSnap: player.BackendSnapshot{State: "playing", DurationSec: 60, PositionSec: 10},
	}
	st.slots[1] = splitSlot{
		channel:    &chB,
		startID:    20,
		nativeSurf: surfB,
		nativeHLS:  nativeHLSLive,
		nativeSnap: player.BackendSnapshot{State: "playing"},
	}

	if !a.enterSplitZoom(st, 0) {
		t.Fatal("enterSplitZoom(0) failed")
	}
	st.globalMuted = true
	a.syncDesktopDisplayAwake()
	if keep, display := a.desktopWakeRequirement(a.desktopMediaPower()); !keep || !display {
		t.Fatalf("zoomed playing tile A: wake = (%t, %t), want (true, true)", keep, display)
	}
	if system.displayAwake != 1 || system.awake != 0 {
		t.Fatalf("zoomed playing tile A: assertions display=%d system=%d, want 1, 0", system.displayAwake, system.awake)
	}

	// Tile A reaches finite EOF while zoomed and muted; tile B stays playing behind it.
	a.applySplitNativeSnapshot(10, 1, surfA, player.BackendSnapshot{State: "ended", DurationSec: 60, PositionSec: 60})
	if keep, display := a.desktopWakeRequirement(a.desktopMediaPower()); !keep || display {
		t.Fatalf("zoomed ended tile A with hidden playing tile B: wake = (%t, %t), want (true, false)", keep, display)
	}
	if system.displayAwake != 0 || system.awake != 1 {
		t.Fatalf("zoomed ended tile A: assertions display=%d system=%d, want 0, 1", system.displayAwake, system.awake)
	}

	// Exiting zoom makes live tile B visible again -> immediately restore display wake.
	if !a.exitSplitZoom(st) {
		t.Fatal("exitSplitZoom failed")
	}
	if keep, display := a.desktopWakeRequirement(a.desktopMediaPower()); !keep || !display {
		t.Fatalf("after exitSplitZoom (tile B visible): wake = (%t, %t), want (true, true)", keep, display)
	}
	if system.displayAwake != 1 || system.awake != 0 {
		t.Fatalf("after exitSplitZoom: assertions display=%d system=%d, want 1, 0", system.displayAwake, system.awake)
	}

	// Re-entering zoom on ended tile A -> immediately downgrade back to system-only wake.
	if !a.enterSplitZoom(st, 0) {
		t.Fatal("second enterSplitZoom(0) failed")
	}
	if system.displayAwake != 0 || system.awake != 1 {
		t.Fatalf("re-zoomed ended tile A: assertions display=%d system=%d, want 0, 1", system.displayAwake, system.awake)
	}

	// Unzoomed grid with only a hidden slot (>= splitLayoutSlotCount) playing keeps display=false.
	a.exitSplitZoom(st)
	st.slots[1] = splitSlot{}
	chC := model.Channel{model.KeyName: "Hidden C", model.KeyURL: "https://example.test/hidden.m3u8"}
	st.slots[2] = splitSlot{
		channel:    &chC,
		startID:    30,
		nativeSurf: newFakeNativePlayerSurface(backendKindAppleplayer),
		nativeHLS:  nativeHLSLive,
		nativeSnap: player.BackendSnapshot{State: "playing"},
	}
	a.syncDesktopDisplayAwake()
	if keep, display := a.desktopWakeRequirement(a.desktopMediaPower()); !keep || display {
		t.Fatalf("unzoomed grid with hidden slot 2 playing: wake = (%t, %t), want (true, false)", keep, display)
	}
	if system.displayAwake != 0 || system.awake != 1 {
		t.Fatalf("unzoomed grid with hidden slot 2 playing: assertions display=%d system=%d, want 0, 1", system.displayAwake, system.awake)
	}
}
