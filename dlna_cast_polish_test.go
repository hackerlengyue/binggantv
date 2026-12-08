package main

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/dlna"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

// newFIFOTestDispatcher installs a single-goroutine FIFO dispatcher on a so
// async DLNA callbacks and guard-proxy setup follow the exact UI-thread
// ordering of a live window without blocking the test goroutine.
func newFIFOTestDispatcher(t *testing.T, a *app) (drain func()) {
	t.Helper()
	queue := make(chan func(), 256)
	done := make(chan struct{})
	exited := make(chan struct{})
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			close(done)
			// Wait for the worker to leave its last callback before the test's
			// own cleanup touches the same UI state (controller Stop, shutdown).
			// Without this the worker's position-update or seek completion
			// raced cleanup under -race.
			select {
			case <-exited:
			case <-time.After(5 * time.Second):
				t.Errorf("test UI dispatcher worker did not exit")
			}
		})
	}
	go func() {
		defer close(exited)
		for {
			select {
			case fn := <-queue:
				fn()
			case <-done:
				return
			}
		}
	}()
	a.dispatchFn = func(fn func()) {
		select {
		case queue <- fn:
		case <-done:
		}
	}
	t.Cleanup(stop)
	return func() {
		barrier := make(chan struct{})
		a.dispatchFn(func() { close(barrier) })
		select {
		case <-barrier:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out draining test UI dispatcher")
		}
	}
}

// TestDLNAReceivedPauseDuringAsyncGuardSetup is the Defect 1 regression:
// holding async guard-proxy setup open while SOAP SetAVTransportURI -> Play ->
// Pause arrives for the same media generation must open the player paused, and
// SetAVTransportURI -> Play -> Pause -> Play must open playing.
func TestDLNAReceivedPauseDuringAsyncGuardSetup(t *testing.T) {
	runCase := func(t *testing.T, actions []string, wantSession, wantPlaying bool) {
		t.Helper()
		a := newApp()
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		a.dlnaRecvGen++
		myGen := a.dlnaRecvGen
		recv := &dlna.Receiver{FriendlyName: "Test Receiver"}
		recv.OnReceive = a.dlnaReceiverOnReceive(myGen)
		a.dlnaRecv = recv
		a.dlnaRecvRunning = true
		a.dlnaPositionMu.Lock()
		a.dlnaRecvActiveGen = myGen
		a.dlnaPositionMu.Unlock()

		addr, err := recv.Start(a.baseContext())
		if err != nil && addr == "" {
			t.Fatalf("recv.Start: %v", err)
		}
		controlURL := "http://" + addr + "/AVTransport/control"

		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		unlock := func() { releaseOnce.Do(func() { close(release) }) }
		prevHook := dlnaCastGuardCreateHook
		dlnaCastGuardCreateHook = func(target *app, _ string) {
			if target != a {
				return
			}
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}
		t.Cleanup(func() {
			unlock()
			dlnaCastGuardCreateHook = prevHook
		})

		client := dlna.NewClient(&http.Client{Timeout: 5 * time.Second})
		// Private-LAN IP literal takes the async guard-proxy path without DNS.
		const castURL = "http://192.168.1.50/movie.mp4"
		if err := client.SetAVTransportURI(t.Context(), controlURL, castURL, "Guard Test"); err != nil {
			t.Fatalf("SetAVTransportURI: %v", err)
		}
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for async guard-proxy worker to start")
		}

		for _, act := range actions {
			switch act {
			case "Play":
				if err := client.Play(t.Context(), controlURL); err != nil {
					t.Fatalf("Play: %v", err)
				}
			case "Pause":
				if err := client.Pause(t.Context(), controlURL); err != nil {
					t.Fatalf("Pause: %v", err)
				}
			case "Stop":
				if err := client.Stop(t.Context(), controlURL); err != nil {
					t.Fatalf("Stop: %v", err)
				}
			}
		}
		// Ensure all SOAP UI callbacks ran while proxy setup is still held open.
		drain()

		// Release proxy setup and wait for the worker completion callback to run.
		unlock()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			var pending bool
			dlnaCastGuardJobs.Range(func(k, _ any) bool {
				if key, ok := k.(dlnaCastGuardJobKey); ok && key.app == a {
					pending = true
					return false
				}
				return true
			})
			drain()
			if !pending {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		var gotSession, gotPlaying bool
		a.dispatchFn(func() {
			gotSession = a.player.sessionActive
			gotPlaying = a.player.playing
		})
		drain()
		if gotSession != wantSession || (wantSession && gotPlaying != wantPlaying) {
			t.Fatalf("actions=%v => sessionActive=%v playing=%v, want sessionActive=%v playing=%v",
				actions, gotSession, gotPlaying, wantSession, wantPlaying)
		}
	}

	t.Run("Play then Pause opens paused", func(t *testing.T) {
		runCase(t, []string{"Play", "Pause"}, true, false)
	})
	t.Run("Play then Pause then Play opens playing", func(t *testing.T) {
		runCase(t, []string{"Play", "Pause", "Play"}, true, true)
	})
	t.Run("Play then Pause then Stop does not open", func(t *testing.T) {
		runCase(t, []string{"Play", "Pause", "Stop"}, false, false)
	})
}

type fakeDLNACastRenderer struct {
	server *httptest.Server

	mu            sync.Mutex
	currentURI    string
	nextURI       string
	trackDuration string
	relTime       string
	seekTargets   []string
	setNextCalls  int
}

func newFakeDLNACastRenderer(t *testing.T) *fakeDLNACastRenderer {
	t.Helper()
	f := &fakeDLNACastRenderer{
		trackDuration: "00:02:00",
		relTime:       "00:00:00",
	}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
		body, _ := io.ReadAll(r.Body)
		bodyStr := string(body)
		extract := func(tag string) string {
			open := "<" + tag + ">"
			closeTag := "</" + tag + ">"
			i := strings.Index(bodyStr, open)
			if i < 0 {
				return ""
			}
			rest := bodyStr[i+len(open):]
			j := strings.Index(rest, closeTag)
			if j < 0 {
				return ""
			}
			return strings.TrimSpace(rest[:j])
		}
		switch action {
		case "SetAVTransportURI":
			uri := extract("CurrentURI")
			f.mu.Lock()
			f.currentURI = uri
			f.relTime = "00:00:00"
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "SetNextAVTransportURI":
			uri := extract("NextURI")
			f.mu.Lock()
			f.nextURI = uri
			f.setNextCalls++
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "Seek":
			target := extract("Target")
			f.mu.Lock()
			f.seekTargets = append(f.seekTargets, target)
			f.relTime = target
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "GetTransportInfo":
			w.Header().Set("Content-Type", "text/xml; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(dlna.BuildSOAPEnvelope("urn:schemas-upnp-org:service:AVTransport:1", "GetTransportInfoResponse",
				"<CurrentTransportState>PLAYING</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"))
		case "GetPositionInfo":
			f.mu.Lock()
			uri, dur, rel := f.currentURI, f.trackDuration, f.relTime
			f.mu.Unlock()
			w.Header().Set("Content-Type", "text/xml; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(dlna.BuildSOAPEnvelope("urn:schemas-upnp-org:service:AVTransport:1", "GetPositionInfoResponse",
				"<TrackDuration>"+dur+"</TrackDuration><RelTime>"+rel+"</RelTime><TrackURI>"+uri+"</TrackURI>"))
		case "GetMediaInfo":
			f.mu.Lock()
			uri, dur := f.currentURI, f.trackDuration
			f.mu.Unlock()
			w.Header().Set("Content-Type", "text/xml; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(dlna.BuildSOAPEnvelope("urn:schemas-upnp-org:service:AVTransport:1", "GetMediaInfoResponse",
				"<MediaDuration>"+dur+"</MediaDuration><CurrentURI>"+uri+"</CurrentURI>"))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeDLNACastRenderer) device(id string) dlna.Device {
	return dlna.Device{
		ID:             id,
		FriendlyName:   "Fake TV",
		AVTransportURL: f.server.URL,
	}
}

func waitUntilCondition(t *testing.T, timeout time.Duration, check func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

// TestDLNACastInitialPositionStartsAtRendererZeroAndTracksPolling is the
// Defect 3 regression: casting a seekable HTTP video that is at 50% local
// playback must start the cast slider at 0 (matching the renderer's actual
// start position) and track subsequent GetPositionInfo updates accurately.
func TestDLNACastInitialPositionStartsAtRendererZeroAndTracksPolling(t *testing.T) {
	a := newApp()
	t.Cleanup(func() {
		if a.dlnaCtrl != nil {
			_ = a.dlnaCtrl.Stop(context.Background())
		}
		a.shutdown()
	})
	drain := newFIFOTestDispatcher(t, a)

	fake := newFakeDLNACastRenderer(t)
	a.dlnaCtrl.SetPollInterval(20 * time.Millisecond)

	const videoURL = "http://192.0.2.31/movie.mp4"
	ch := model.Channel{
		model.KeyName:              "Movie",
		model.KeyURL:               videoURL,
		model.KeyMediaMode:         "vod",
		model.KeySkipGlobalHeaders: "1",
		model.KeySourceDirectProxy: "1",
	}
	ch.EnsureKey()
	a.player.channel = ch
	a.player.playlist = []model.Channel{ch}
	a.player.playlistIdx = 0
	a.player.sessionActive = true
	a.player.knownDuration = 2 * time.Minute
	a.player.seekPos = 0.5 // 50% local playback (1m out of 2m)
	a.player.dlnaEnhanced = false

	dev := fake.device("uuid:defect3-tv")
	a.dispatchFn(func() { a.castToDLNADeviceAsync(dev) })
	waitUntilCondition(t, 3*time.Second, func() bool {
		var st dlna.CastStatus
		a.dispatchFn(func() { st = a.player.dlnaStatus })
		drain()
		if st.Error != "" {
			t.Fatalf("castToDLNADeviceAsync failed: %s", st.Error)
		}
		return st.State == dlna.CastCasting
	}, "cast to enter CastCasting")

	var initSeekPos float64
	a.dispatchFn(func() { initSeekPos = a.player.dlnaSeekPos })
	drain()
	if initSeekPos != 0 {
		t.Fatalf("initial dlnaSeekPos = %v, want 0 (must not copy 50%% local playback position)", initSeekPos)
	}

	// Renderer advances to 00:00:30 out of 00:02:00 (25%).
	fake.mu.Lock()
	fake.relTime = "00:00:30"
	fake.mu.Unlock()

	waitUntilCondition(t, 3*time.Second, func() bool {
		var pos float64
		a.dispatchFn(func() { pos = a.player.dlnaSeekPos })
		drain()
		return math.Abs(pos-0.25) < 0.01
	}, "dlnaSeekPos to track 00:00:30 / 00:02:00 = 0.25")

	// Renderer advances to 00:01:30 out of 00:02:00 (75%).
	fake.mu.Lock()
	fake.relTime = "00:01:30"
	fake.mu.Unlock()

	waitUntilCondition(t, 3*time.Second, func() bool {
		var pos float64
		a.dispatchFn(func() { pos = a.player.dlnaSeekPos })
		drain()
		return math.Abs(pos-0.75) < 0.01
	}, "dlnaSeekPos to track 00:01:30 / 00:02:00 = 0.75")
}

// TestDLNAPreloadedTrackAdvanceUpdatesSeekWindowAndDisablesWhenUnknown is the
// Defect 4 regression: advancing from a 2-minute cast URI to a preloaded
// 10-minute URI within the same cast session must disable seeking while the
// new track's duration is unknown (never reusing the stale 2-minute duration),
// update the seek window to 10 minutes once known, and send a 5-minute Seek
// when dragging the slider to 50%.
func TestDLNAPreloadedTrackAdvanceUpdatesSeekWindowAndDisablesWhenUnknown(t *testing.T) {
	a := newApp()
	t.Cleanup(func() {
		if a.dlnaCtrl != nil {
			_ = a.dlnaCtrl.Stop(context.Background())
		}
		a.shutdown()
	})
	drain := newFIFOTestDispatcher(t, a)

	fake := newFakeDLNACastRenderer(t)
	a.dlnaCtrl.SetPollInterval(20 * time.Millisecond)

	const (
		uriA = "http://192.0.2.41/track-a.mp4"
		uriB = "http://192.0.2.41/track-b.mp4"
	)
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
	a.player.knownDuration = 2 * time.Minute
	a.player.dlnaEnhanced = false

	dev := fake.device("uuid:defect4-tv")
	a.dispatchFn(func() { a.castToDLNADeviceAsync(dev) })
	waitUntilCondition(t, 3*time.Second, func() bool {
		var st dlna.CastStatus
		a.dispatchFn(func() { st = a.player.dlnaStatus })
		drain()
		if st.Error != "" {
			t.Fatalf("castToDLNADeviceAsync failed: %s", st.Error)
		}
		return st.State == dlna.CastCasting
	}, "initial cast to enter CastCasting")

	// Preload Track B onto the active renderer session.
	a.dispatchFn(func() { a.preloadNextChannelToDLNA() })
	waitUntilCondition(t, 3*time.Second, func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return fake.setNextCalls == 1 && fake.nextURI == uriB
	}, "SetNextAVTransportURI for Track B")

	// Renderer advances to Track B, initially with unknown duration (00:00:00).
	// Seeking must be disabled instead of reusing Track A's stale 2m duration.
	fake.mu.Lock()
	fake.currentURI = uriB
	fake.trackDuration = "00:00:00"
	fake.relTime = "00:00:00"
	fake.mu.Unlock()

	waitUntilCondition(t, 3*time.Second, func() bool {
		var seekable bool
		var dur time.Duration
		a.dispatchFn(func() {
			seekable, dur = a.activeDLNACastSeekWindow(true, 2*time.Minute)
		})
		drain()
		return !seekable && dur == 0
	}, "seek window to disable when Track B duration is unknown")

	// Renderer now reports Track B's 10-minute duration.
	fake.mu.Lock()
	fake.trackDuration = "00:10:00"
	fake.relTime = "00:00:00"
	fake.mu.Unlock()

	var castDur time.Duration
	waitUntilCondition(t, 3*time.Second, func() bool {
		var seekable bool
		a.dispatchFn(func() {
			seekable, castDur = a.activeDLNACastSeekWindow(true, 2*time.Minute)
		})
		drain()
		return seekable && castDur == 10*time.Minute
	}, "seek window to update to Track B's 10-minute duration")

	// Dragging the cast slider to 50% must send a 5-minute Seek (00:05:00),
	// not 1 minute from Track A's old 2-minute duration.
	a.dispatchFn(func() {
		a.player.dlnaSeekPos = 0.5
		target := time.Duration(a.player.dlnaSeekPos * float64(castDur))
		a.queueDLNASeekAsync(target)
	})
	waitUntilCondition(t, 3*time.Second, func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return len(fake.seekTargets) > 0
	}, "Seek SOAP command for Track B")

	fake.mu.Lock()
	gotTarget := fake.seekTargets[len(fake.seekTargets)-1]
	fake.mu.Unlock()
	if gotTarget != "00:05:00" {
		t.Fatalf("Seek target at 50%% of Track B = %q, want 00:05:00", gotTarget)
	}
}

// TestDLNAReceivedSeekForPendingCastDoesNotSeekPreviousCast verifies Finding 1:
// when Cast A is still attached in the player while Cast B's async guard proxy
// is opening, a SOAP Seek for Cast B must NOT seek Cast A, and once Cast B
// opens (whether paused or playing) Cast B must start at the requested seek
// position.
func TestDLNAReceivedSeekForPendingCastDoesNotSeekPreviousCast(t *testing.T) {
	for _, tc := range []struct {
		name        string
		sendPlayB   bool
		wantPlaying bool
	}{
		{name: "pending cast B opens paused with seek target", sendPlayB: false, wantPlaying: false},
		{name: "pending cast B opens playing with seek target", sendPlayB: true, wantPlaying: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			t.Cleanup(func() {
				a.stopDLNAGuardProxy()
				a.stopDLNAReceiver()
				a.shutdown()
			})
			drain := newFIFOTestDispatcher(t, a)

			a.dlnaRecvGen++
			myGen := a.dlnaRecvGen
			recv := &dlna.Receiver{FriendlyName: "Seek Guard Receiver"}
			recv.OnReceive = a.dlnaReceiverOnReceive(myGen)
			a.dlnaRecv = recv
			a.dlnaRecvRunning = true
			a.dlnaPositionMu.Lock()
			a.dlnaRecvActiveGen = myGen
			a.dlnaPositionMu.Unlock()

			addr, err := recv.Start(a.baseContext())
			if err != nil && addr == "" {
				t.Fatalf("recv.Start: %v", err)
			}
			controlURL := "http://" + addr + "/AVTransport/control"
			client := dlna.NewClient(&http.Client{Timeout: 5 * time.Second})

			// Step 1: Open Cast A (private LAN IP) and wait for its async guard
			// proxy to finish so Cast A is genuinely active in the player.
			const castAURL = "http://192.168.1.50/cast-a.mp4"
			if err := client.SetAVTransportURI(t.Context(), controlURL, castAURL, "Cast A"); err != nil {
				t.Fatalf("SetAVTransportURI A: %v", err)
			}
			if err := client.Play(t.Context(), controlURL); err != nil {
				t.Fatalf("Play A: %v", err)
			}
			waitUntilCondition(t, 3*time.Second, func() bool {
				var active bool
				var pending bool
				dlnaCastGuardJobs.Range(func(k, _ any) bool {
					if key, ok := k.(dlnaCastGuardJobKey); ok && key.app == a {
						pending = true
						return false
					}
					return true
				})
				a.dispatchFn(func() {
					active = a.player.sessionActive && a.player.dlnaMediaGen > 0
				})
				drain()
				return active && !pending
			}, "Cast A to open")

			// Attach a fake ready native surface to Cast A so activePlayerAttached()
			// and activePlayerReady() are both true on Cast A.
			surfA := newFakeNativePlayerSurface("test")
			var mediaGenA uint64
			a.dispatchFn(func() {
				a.player.nativeActive = true
				a.player.nativeSurf = surfA
				a.player.nativeSnap = player.BackendSnapshot{
					State:       "playing",
					DurationSec: 120,
				}
				a.player.knownDuration = 2 * time.Minute
				a.player.pendingSeek = nil
				mediaGenA = a.player.dlnaMediaGen
			})
			drain()
			if mediaGenA == 0 {
				t.Fatal("Cast A did not establish a non-zero dlnaMediaGen")
			}

			// Step 2: Hold async guard-proxy setup open for incoming Cast B.
			enteredB := make(chan struct{}, 1)
			releaseB := make(chan struct{})
			var releaseOnce sync.Once
			unlockB := func() { releaseOnce.Do(func() { close(releaseB) }) }
			prevHook := dlnaCastGuardCreateHook
			const castBURL = "http://192.168.1.51/cast-b.mp4"
			dlnaCastGuardCreateHook = func(target *app, rawURL string) {
				if target != a || rawURL != castBURL {
					return
				}
				select {
				case enteredB <- struct{}{}:
				default:
				}
				<-releaseB
			}
			t.Cleanup(func() {
				unlockB()
				dlnaCastGuardCreateHook = prevHook
			})

			if err := client.SetAVTransportURI(t.Context(), controlURL, castBURL, "Cast B"); err != nil {
				t.Fatalf("SetAVTransportURI B: %v", err)
			}
			select {
			case <-enteredB:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for Cast B async guard worker")
			}

			// Step 3: Send Seek(45s) for Cast B while Cast A is STILL attached!
			const wantSeek = 45 * time.Second
			if err := client.Seek(t.Context(), controlURL, wantSeek); err != nil {
				t.Fatalf("Seek B: %v", err)
			}
			if tc.sendPlayB {
				if err := client.Play(t.Context(), controlURL); err != nil {
					t.Fatalf("Play B: %v", err)
				}
			}
			drain()

			// Cast A's attached surface must NOT have been sought!
			surfA.mu.Lock()
			gotSeekA := surfA.seekPos
			surfA.mu.Unlock()
			var pendingSeekOnA *playbackSeek
			var currentGenWhileBOpening uint64
			a.dispatchFn(func() {
				pendingSeekOnA = a.player.pendingSeek
				currentGenWhileBOpening = a.player.dlnaMediaGen
			})
			drain()
			if gotSeekA != 0 || pendingSeekOnA != nil {
				t.Fatalf("Seek for pending Cast B touched Cast A: surfA.seekPos=%v pendingSeekOnA=%+v", gotSeekA, pendingSeekOnA)
			}
			if currentGenWhileBOpening != mediaGenA {
				t.Fatalf("dlnaMediaGen changed prematurely while Cast B guard was open: got %d, want %d", currentGenWhileBOpening, mediaGenA)
			}

			// Step 4: Release Cast B's guard proxy and wait for Cast B to open.
			unlockB()
			waitUntilCondition(t, 3*time.Second, func() bool {
				var pending bool
				dlnaCastGuardJobs.Range(func(k, _ any) bool {
					if key, ok := k.(dlnaCastGuardJobKey); ok && key.app == a {
						pending = true
						return false
					}
					return true
				})
				drain()
				return !pending
			}, "Cast B guard job to complete")

			var gotPlaying bool
			var gotMediaGen uint64
			var gotPendingSeek time.Duration
			var hasPendingSeek bool
			a.dispatchFn(func() {
				gotPlaying = a.player.playing
				gotMediaGen = a.player.dlnaMediaGen
				if a.player.pendingSeek != nil {
					hasPendingSeek = true
					gotPendingSeek = a.player.pendingSeek.target
				}
			})
			drain()
			if gotMediaGen <= mediaGenA {
				t.Fatalf("Cast B did not open with newer dlnaMediaGen: got %d, A was %d", gotMediaGen, mediaGenA)
			}
			if gotPlaying != tc.wantPlaying {
				t.Fatalf("Cast B playing = %v, want %v", gotPlaying, tc.wantPlaying)
			}
			if !hasPendingSeek || gotPendingSeek != wantSeek {
				t.Fatalf("Cast B pendingSeek = (%v, %v), want (true, %v)", hasPendingSeek, gotPendingSeek, wantSeek)
			}
		})
	}
}

// TestDLNAEquivalentURISpellingDoesNotTriggerFalseTrackChange verifies Finding 5
// on the UI/player side: equivalent HTTP URI spellings (default port :80, case,
// unreserved percent-escape %7E vs ~) neither cause a false track change nor
// break preloaded queued track metadata lookup.
func TestDLNAEquivalentURISpellingDoesNotTriggerFalseTrackChange(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)
	ctrl := dlna.NewController(nil)
	a.dlnaCtrl = ctrl

	const (
		uriA      = "http://192.0.2.50:80/track-~a.mp4"
		uriAEquiv = "HTTP://192.0.2.50/track-%7Ea.mp4"
		uriB      = "http://192.0.2.50:80/track-~b.mp4"
		uriBEquiv = "HTTP://192.0.2.50/track-%7Eb.mp4"
	)
	a.player.dlnaStatus = dlna.CastStatus{State: dlna.CastCasting, StreamURL: uriA}
	a.dlnaCastSeek.pending = map[uint64]dlnaCastSeekMeta{
		1: {finite: true, duration: 2 * time.Minute, sourceURL: uriA},
	}
	a.commitDLNACastPendingSeekMetadata(1, 10, uriA)
	a.recordDLNAQueuedTrack(10, uriB, true, 10*time.Minute)

	// Poll returns equivalent spelling of Track A with TrackDuration=0: must
	// NOT trigger a false track advance or wipe Track A's 2-minute duration.
	a.applyDLNAPositionUpdate(ctrl, 10, dlna.PositionInfo{
		TrackURI:      uriAEquiv,
		TrackDuration: 0,
		RelTime:       30 * time.Second,
		Epoch:         1,
	})
	if a.dlnaCastSeek.trackAdvanced {
		t.Fatal("equivalent URI spelling caused false trackAdvanced=true")
	}
	seekable, dur := a.activeDLNACastSeekWindow(true, 2*time.Minute)
	if !seekable || dur != 2*time.Minute {
		t.Fatalf("seek window after equivalent Track A URI = (%v, %v), want (true, 2m)", seekable, dur)
	}
	if math.Abs(a.player.dlnaSeekPos-0.25) > 0.01 {
		t.Fatalf("dlnaSeekPos = %v, want 0.25", a.player.dlnaSeekPos)
	}

	// Poll advances to equivalent spelling of preloaded Track B: must match
	// queued metadata and pick up Track B's 10-minute duration.
	a.applyDLNAPositionUpdate(ctrl, 10, dlna.PositionInfo{
		TrackURI:      uriBEquiv,
		TrackDuration: 0,
		RelTime:       2 * time.Minute,
		Epoch:         1,
	})
	if !a.dlnaCastSeek.trackAdvanced {
		t.Fatal("advancing to Track B did not set trackAdvanced=true")
	}
	seekable, dur = a.activeDLNACastSeekWindow(true, 2*time.Minute)
	if !seekable || dur != 10*time.Minute {
		t.Fatalf("seek window after equivalent Track B URI = (%v, %v), want (true, 10m)", seekable, dur)
	}
	if math.Abs(a.player.dlnaSeekPos-0.20) > 0.01 {
		t.Fatalf("dlnaSeekPos on Track B = %v, want 0.20", a.player.dlnaSeekPos)
	}
}

// TestDLNAPositionAndSeekOrdering verifies all three parts of Finding 6:
// (a) a pre-seek poll delivered after Seek finishes does not snap the slider back;
// (b) a poll delivered while the user is actively dragging does not overwrite dlnaSeekPos;
// (c) a coalesced pending seek for Track A is dropped when Track B begins within the same cast.
func TestDLNAPositionAndSeekOrdering(t *testing.T) {
	t.Run("stale pre-seek poll arriving after Seek completion does not snap slider back", func(t *testing.T) {
		a := newApp()
		t.Cleanup(func() {
			if a.dlnaCtrl != nil {
				_ = a.dlnaCtrl.Stop(context.Background())
			}
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		fake := newFakeDLNACastRenderer(t)
		a.dlnaCtrl.SetPollInterval(time.Hour) // manual polls to control exact interleaving

		const uriA = "http://192.0.2.60/track-a.mp4"
		ch := model.Channel{
			model.KeyName:              "Track A",
			model.KeyURL:               uriA,
			model.KeyMediaMode:         "vod",
			model.KeySkipGlobalHeaders: "1",
			model.KeySourceDirectProxy: "1",
		}
		ch.EnsureKey()
		a.player.channel = ch
		a.player.playlist = []model.Channel{ch}
		a.player.sessionActive = true
		a.player.knownDuration = 2 * time.Minute
		a.player.dlnaEnhanced = false

		dev := fake.device("uuid:ordering-epoch-tv")
		a.dispatchFn(func() { a.castToDLNADeviceAsync(dev) })
		waitUntilCondition(t, 3*time.Second, func() bool {
			var st dlna.CastStatus
			a.dispatchFn(func() { st = a.player.dlnaStatus })
			drain()
			return st.State == dlna.CastCasting
		}, "cast to enter CastCasting")

		castID := a.dlnaCtrl.ActiveCastID()
		preSeekEpoch := a.dlnaCtrl.PositionEpoch()

		// User seeks to 75% (00:01:30) and Seek finishes, clearing dlnaSeekInFlight.
		a.dispatchFn(func() {
			a.player.dlnaSeekPos = 0.75
			a.queueDLNASeekAsync(90 * time.Second)
		})
		waitUntilCondition(t, 3*time.Second, func() bool {
			var inFlight bool
			a.dispatchFn(func() { inFlight = a.player.dlnaSeekInFlight })
			drain()
			fake.mu.Lock()
			seeks := len(fake.seekTargets)
			fake.mu.Unlock()
			return !inFlight && seeks == 1
		}, "Seek to complete and clear dlnaSeekInFlight")

		// Delayed pre-seek poll (captured at preSeekEpoch with RelTime=10s) now
		// arrives at the UI after Seek already completed: must be ignored!
		var posAfterStale float64
		a.dispatchFn(func() {
			a.applyDLNAPositionUpdate(a.dlnaCtrl, castID, dlna.PositionInfo{
				TrackURI:      uriA,
				TrackDuration: 2 * time.Minute,
				RelTime:       10 * time.Second,
				Epoch:         preSeekEpoch,
			})
			posAfterStale = a.player.dlnaSeekPos
		})
		drain()
		if math.Abs(posAfterStale-0.75) > 0.01 {
			t.Fatalf("stale pre-seek poll snapped dlnaSeekPos to %v, want 0.75", posAfterStale)
		}

		// A fresh post-seek poll (Epoch >= PositionEpoch()) IS accepted.
		postSeekEpoch := a.dlnaCtrl.PositionEpoch()
		var posAfterFresh float64
		a.dispatchFn(func() {
			a.applyDLNAPositionUpdate(a.dlnaCtrl, castID, dlna.PositionInfo{
				TrackURI:      uriA,
				TrackDuration: 2 * time.Minute,
				RelTime:       96 * time.Second,
				Epoch:         postSeekEpoch,
			})
			posAfterFresh = a.player.dlnaSeekPos
		})
		drain()
		if math.Abs(posAfterFresh-0.80) > 0.01 {
			t.Fatalf("fresh post-seek poll gave dlnaSeekPos = %v, want 0.80", posAfterFresh)
		}
	})

	t.Run("poll during active drag updates rendererPos without overwriting dlnaSeekPos", func(t *testing.T) {
		a := newApp()
		t.Cleanup(a.shutdown)
		ctrl := dlna.NewController(nil)
		a.dlnaCtrl = ctrl

		const uriA = "http://192.0.2.61/track-a.mp4"
		a.player.dlnaStatus = dlna.CastStatus{State: dlna.CastCasting, StreamURL: uriA}
		a.dlnaCastSeek.pending = map[uint64]dlnaCastSeekMeta{
			1: {finite: true, duration: 2 * time.Minute, sourceURL: uriA},
		}
		a.commitDLNACastPendingSeekMetadata(1, 11, uriA)

		a.dlnaCastSeek.dragging = true
		a.player.dlnaSeekPos = 0.65
		a.applyDLNAPositionUpdate(ctrl, 11, dlna.PositionInfo{
			TrackURI:      uriA,
			TrackDuration: 2 * time.Minute,
			RelTime:       12 * time.Second, // 0.10
			Epoch:         1,
		})
		if math.Abs(a.player.dlnaSeekPos-0.65) > 0.001 {
			t.Fatalf("poll overwrote active drag dlnaSeekPos to %v, want 0.65", a.player.dlnaSeekPos)
		}
		if math.Abs(a.dlnaCastSeek.rendererPos-0.10) > 0.001 {
			t.Fatalf("rendererPos = %v, want 0.10", a.dlnaCastSeek.rendererPos)
		}
	})

	t.Run("coalesced pending seek for Track A is dropped when Track B starts within same cast", func(t *testing.T) {
		a := newApp()
		t.Cleanup(func() {
			if a.dlnaCtrl != nil {
				_ = a.dlnaCtrl.Stop(context.Background())
			}
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		// Fake renderer that blocks the first Seek so we can coalesce a second
		// Track A seek and advance the track before the first Seek returns.
		seek1Entered := make(chan struct{}, 1)
		seek1Release := make(chan struct{})
		var releaseOnce sync.Once
		unlockSeek1 := func() { releaseOnce.Do(func() { close(seek1Release) }) }
		t.Cleanup(unlockSeek1)

		var (
			mu          sync.Mutex
			seekTargets []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
			body, _ := io.ReadAll(r.Body)
			bodyStr := string(body)
			switch action {
			case "Seek":
				start := strings.Index(bodyStr, "<Target>")
				end := strings.Index(bodyStr, "</Target>")
				target := ""
				if start >= 0 && end > start+len("<Target>") {
					target = strings.TrimSpace(bodyStr[start+len("<Target>") : end])
				}
				mu.Lock()
				seekTargets = append(seekTargets, target)
				n := len(seekTargets)
				mu.Unlock()
				if n == 1 {
					select {
					case seek1Entered <- struct{}{}:
					default:
					}
					select {
					case <-seek1Release:
					case <-r.Context().Done():
					}
				}
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		t.Cleanup(srv.Close)

		a.dlnaCtrl.SetPollInterval(time.Hour)
		const (
			uriA = "http://192.0.2.62/track-a.mp4"
			uriB = "http://192.0.2.62/track-b.mp4"
		)
		ch := model.Channel{
			model.KeyName:              "Track A",
			model.KeyURL:               uriA,
			model.KeyMediaMode:         "vod",
			model.KeySkipGlobalHeaders: "1",
			model.KeySourceDirectProxy: "1",
		}
		ch.EnsureKey()
		a.player.channel = ch
		a.player.playlist = []model.Channel{ch}
		a.player.sessionActive = true
		a.player.knownDuration = 2 * time.Minute
		a.player.dlnaEnhanced = false

		dev := dlna.Device{ID: "uuid:coalesced-track-rev", FriendlyName: "TV", AVTransportURL: srv.URL}
		a.dispatchFn(func() { a.castToDLNADeviceAsync(dev) })
		waitUntilCondition(t, 3*time.Second, func() bool {
			var st dlna.CastStatus
			a.dispatchFn(func() { st = a.player.dlnaStatus })
			drain()
			return st.State == dlna.CastCasting
		}, "cast to enter CastCasting")

		castID := a.dlnaCtrl.ActiveCastID()

		// Issue Seek #1 (30s) and coalesce Seek #2 (90s) while Seek #1 is in flight.
		a.dispatchFn(func() {
			a.queueDLNASeekAsync(30 * time.Second)
			a.queueDLNASeekAsync(90 * time.Second)
		})
		select {
		case <-seek1Entered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for first Seek to reach renderer")
		}
		drain()

		// While Seek #1 is in flight, the renderer advances to Track B (same castID!).
		a.dispatchFn(func() {
			a.applyDLNAPositionUpdate(a.dlnaCtrl, castID, dlna.PositionInfo{
				TrackURI:      uriB,
				TrackDuration: 10 * time.Minute,
				RelTime:       0,
				Epoch:         a.dlnaCtrl.PositionEpoch(),
			})
		})
		drain()

		// Release Seek #1 and wait for dlnaSeekInFlight to clear.
		unlockSeek1()
		waitUntilCondition(t, 3*time.Second, func() bool {
			var inFlight bool
			a.dispatchFn(func() { inFlight = a.player.dlnaSeekInFlight })
			drain()
			return !inFlight
		}, "Seek #1 completion to clear dlnaSeekInFlight")

		// Give any erroneous follow-up seek a brief window, then verify Seek #2
		// (00:01:30 for Track A) was NEVER sent to Track B!
		drain()
		mu.Lock()
		got := append([]string(nil), seekTargets...)
		mu.Unlock()
		if len(got) != 1 || got[0] != "00:00:30" {
			t.Fatalf("Seek targets sent = %v, want only [00:00:30] (coalesced Track A seek must be dropped on track change)", got)
		}
	})

	t.Run("position fault fallback after successful seek preserves slider at 50 percent", func(t *testing.T) {
		a := newApp()
		t.Cleanup(func() {
			if a.dlnaCtrl != nil {
				_ = a.dlnaCtrl.Stop(context.Background())
			}
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		const uriA = "http://192.0.2.63/track-a.mp4"
		var (
			failPos        atomic.Bool
			mediaFallbacks atomic.Int32
			seekCalls      atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
			switch action {
			case "GetTransportInfo":
				w.Header().Set("Content-Type", "text/xml; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(dlna.BuildSOAPEnvelope("urn:schemas-upnp-org:service:AVTransport:1", "GetTransportInfoResponse",
					"<CurrentTransportState>PLAYING</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"))
			case "GetPositionInfo":
				if failPos.Load() {
					w.Header().Set("Content-Type", "text/xml; charset=utf-8")
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write(dlna.BuildSOAPEnvelope("http://schemas.xmlsoap.org/soap/envelope/", "Fault",
						"<faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail><UPnPError xmlns=\"urn:schemas-upnp-org:control-1-0\"><errorCode>501</errorCode><errorDescription>Action Failed</errorDescription></UPnPError></detail>"))
					return
				}
				w.Header().Set("Content-Type", "text/xml; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(dlna.BuildSOAPEnvelope("urn:schemas-upnp-org:service:AVTransport:1", "GetPositionInfoResponse",
					"<TrackDuration>00:02:00</TrackDuration><RelTime>00:01:00</RelTime><TrackURI>"+uriA+"</TrackURI>"))
			case "GetMediaInfo":
				if failPos.Load() {
					mediaFallbacks.Add(1)
				}
				w.Header().Set("Content-Type", "text/xml; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(dlna.BuildSOAPEnvelope("urn:schemas-upnp-org:service:AVTransport:1", "GetMediaInfoResponse",
					"<MediaDuration>00:02:00</MediaDuration><CurrentURI>"+uriA+"</CurrentURI>"))
			case "Seek":
				seekCalls.Add(1)
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		t.Cleanup(srv.Close)

		a.dlnaCtrl.SetPollInterval(15 * time.Millisecond)
		ch := model.Channel{
			model.KeyName:              "Track A",
			model.KeyURL:               uriA,
			model.KeyMediaMode:         "vod",
			model.KeySkipGlobalHeaders: "1",
			model.KeySourceDirectProxy: "1",
		}
		ch.EnsureKey()
		a.player.channel = ch
		a.player.playlist = []model.Channel{ch}
		a.player.sessionActive = true
		a.player.knownDuration = 2 * time.Minute
		a.player.dlnaEnhanced = false

		dev := dlna.Device{ID: "uuid:pos-fault-seek", FriendlyName: "TV", AVTransportURL: srv.URL}
		a.dispatchFn(func() { a.castToDLNADeviceAsync(dev) })
		waitUntilCondition(t, 3*time.Second, func() bool {
			var st dlna.CastStatus
			a.dispatchFn(func() { st = a.player.dlnaStatus })
			drain()
			return st.State == dlna.CastCasting
		}, "cast to enter CastCasting")

		// User seeks to 50% (00:01:00) and Seek finishes cleanly.
		a.dispatchFn(func() {
			a.player.dlnaSeekPos = 0.50
			a.queueDLNASeekAsync(time.Minute)
		})
		waitUntilCondition(t, 3*time.Second, func() bool {
			var inFlight bool
			a.dispatchFn(func() { inFlight = a.player.dlnaSeekInFlight })
			drain()
			return !inFlight && seekCalls.Load() == 1
		}, "Seek to 50% to complete")

		// Now GetPositionInfo faults on subsequent polls and falls back to
		// GetMediaInfo; the slider must stay at 0.50 instead of snapping to 0.
		failPos.Store(true)
		waitUntilCondition(t, 3*time.Second, func() bool {
			return mediaFallbacks.Load() >= 2
		}, "at least 2 GetPositionInfo fault -> GetMediaInfo fallback polls")
		drain()

		var gotPos float64
		a.dispatchFn(func() { gotPos = a.player.dlnaSeekPos })
		drain()
		if math.Abs(gotPos-0.50) > 0.01 {
			t.Fatalf("dlnaSeekPos after GetPositionInfo fault fallback = %v, want 0.50", gotPos)
		}
	})

	t.Run("stale-track Seek queued while monitor advances to Track B never reaches Track B and sets no error", func(t *testing.T) {
		a := newApp()
		t.Cleanup(func() {
			if a.dlnaCtrl != nil {
				_ = a.dlnaCtrl.Stop(context.Background())
			}
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		const (
			uriA = "http://192.0.2.64/track-a.mp4"
			uriB = "http://192.0.2.64/track-b.mp4"
		)
		var (
			mu          sync.Mutex
			curURI      = uriA
			holdPoll    atomic.Bool
			pollEntered = make(chan struct{}, 1)
			pollRelease = make(chan struct{})
			releaseOnce sync.Once
			seekCalls   atomic.Int32
		)
		unlockPoll := func() { releaseOnce.Do(func() { close(pollRelease) }) }
		t.Cleanup(unlockPoll)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
			switch action {
			case "GetTransportInfo":
				w.Header().Set("Content-Type", "text/xml; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(dlna.BuildSOAPEnvelope("urn:schemas-upnp-org:service:AVTransport:1", "GetTransportInfoResponse",
					"<CurrentTransportState>PLAYING</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"))
			case "GetPositionInfo":
				if holdPoll.CompareAndSwap(true, false) {
					select {
					case pollEntered <- struct{}{}:
					default:
					}
					select {
					case <-pollRelease:
					case <-r.Context().Done():
					}
				}
				mu.Lock()
				u := curURI
				mu.Unlock()
				w.Header().Set("Content-Type", "text/xml; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(dlna.BuildSOAPEnvelope("urn:schemas-upnp-org:service:AVTransport:1", "GetPositionInfoResponse",
					"<TrackDuration>00:05:00</TrackDuration><RelTime>00:00:10</RelTime><TrackURI>"+u+"</TrackURI>"))
			case "Seek":
				seekCalls.Add(1)
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		t.Cleanup(srv.Close)

		a.dlnaCtrl.SetPollInterval(15 * time.Millisecond)
		ch := model.Channel{
			model.KeyName:              "Track A",
			model.KeyURL:               uriA,
			model.KeyMediaMode:         "vod",
			model.KeySkipGlobalHeaders: "1",
			model.KeySourceDirectProxy: "1",
		}
		ch.EnsureKey()
		a.player.channel = ch
		a.player.playlist = []model.Channel{ch}
		a.player.sessionActive = true
		a.player.knownDuration = 5 * time.Minute
		a.player.dlnaEnhanced = false

		dev := dlna.Device{ID: "uuid:ui-stale-track-seek", FriendlyName: "TV", AVTransportURL: srv.URL}
		a.dispatchFn(func() { a.castToDLNADeviceAsync(dev) })
		waitUntilCondition(t, 3*time.Second, func() bool {
			var st dlna.CastStatus
			a.dispatchFn(func() { st = a.player.dlnaStatus })
			drain()
			return st.State == dlna.CastCasting
		}, "cast to enter CastCasting")

		// Switch renderer to Track B and hold the monitor's GetPositionInfo
		// poll while it owns the controller command gate.
		mu.Lock()
		curURI = uriB
		mu.Unlock()
		holdPoll.Store(true)
		select {
		case <-pollEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for monitor poll to enter GetPositionInfo")
		}

		// Queue a Track A Seek from the UI while the monitor holds the gate.
		a.dispatchFn(func() { a.queueDLNASeekAsync(90 * time.Second) })
		drain()
		time.Sleep(30 * time.Millisecond)
		unlockPoll()

		waitUntilCondition(t, 3*time.Second, func() bool {
			var inFlight bool
			a.dispatchFn(func() { inFlight = a.player.dlnaSeekInFlight })
			drain()
			return !inFlight
		}, "stale-track UI seek to settle")

		var gotErr string
		a.dispatchFn(func() { gotErr = a.player.dlnaStatus.Error })
		drain()
		if seekCalls.Load() != 0 {
			t.Fatalf("renderer received %d Seek call(s) on Track B, want 0", seekCalls.Load())
		}
		if gotErr != "" {
			t.Fatalf("stale-track Seek surfaced error %q, want empty", gotErr)
		}
	})

	t.Run("CE6 live GetPositionInfo stale-track Seek syncs advanced track without fatal error or pending leak", func(t *testing.T) {
		a := newApp()
		t.Cleanup(func() {
			if a.dlnaCtrl != nil {
				_ = a.dlnaCtrl.Stop(context.Background())
			}
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		fake := newFakeDLNACastRenderer(t)
		// Pause periodic monitor polling so only ctrl.Seek's own live
		// GetPositionInfo probe can discover the renderer's silent track advance.
		a.dlnaCtrl.SetPollInterval(time.Hour)

		const (
			uriA = "http://192.0.2.65/track-a.mp4"
			uriB = "http://192.0.2.65/track-b.mp4"
		)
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
		a.player.knownDuration = 2 * time.Minute
		a.player.dlnaEnhanced = false

		dev := fake.device("uuid:ce6-live-probe-tv")
		a.dispatchFn(func() { a.castToDLNADeviceAsync(dev) })
		waitUntilCondition(t, 3*time.Second, func() bool {
			var st dlna.CastStatus
			a.dispatchFn(func() { st = a.player.dlnaStatus })
			drain()
			return st.State == dlna.CastCasting
		}, "cast to enter CastCasting")

		a.dispatchFn(func() { a.preloadNextChannelToDLNA() })
		waitUntilCondition(t, 3*time.Second, func() bool {
			fake.mu.Lock()
			defer fake.mu.Unlock()
			return fake.setNextCalls == 1 && fake.nextURI == uriB
		}, "SetNextAVTransportURI for Track B")

		// Renderer silently advances to Track B (10m duration, currently at 1m = 10%)
		// before any periodic monitor poll runs.
		fake.mu.Lock()
		fake.currentURI = uriB
		fake.trackDuration = "00:10:00"
		fake.relTime = "00:01:00"
		fake.mu.Unlock()

		// User drags cast slider to 75% of Track A and queues two coalesced seeks.
		a.dispatchFn(func() {
			a.player.dlnaSeekPos = 0.75
			a.queueDLNASeekAsync(90 * time.Second)
			a.queueDLNASeekAsync(105 * time.Second)
		})

		waitUntilCondition(t, 3*time.Second, func() bool {
			var inFlight, hasPending bool
			a.dispatchFn(func() {
				inFlight = a.player.dlnaSeekInFlight
				hasPending = a.player.dlnaSeekHasPending
			})
			drain()
			return !inFlight && !hasPending
		}, "CE#6 stale-track seek and coalesced pending seek to settle")
		drain()

		fake.mu.Lock()
		seeksSent := len(fake.seekTargets)
		fake.mu.Unlock()
		if seeksSent != 0 {
			t.Fatalf("renderer received %d SOAP Seek call(s) on advanced Track B, want 0", seeksSent)
		}

		var (
			gotErr      string
			gotPos      float64
			gotSeekable bool
			gotDur      time.Duration
		)
		a.dispatchFn(func() {
			gotErr = a.player.dlnaStatus.Error
			gotPos = a.player.dlnaSeekPos
			gotSeekable, gotDur = a.activeDLNACastSeekWindow(true, 2*time.Minute)
		})
		drain()
		if gotErr != "" {
			t.Fatalf("CE#6 stale-track seek set fatal error %q, want empty", gotErr)
		}
		if !gotSeekable || gotDur != 10*time.Minute {
			t.Fatalf("seek window after CE#6 live probe = (%v, %v), want (true, 10m)", gotSeekable, gotDur)
		}
		if math.Abs(gotPos-0.10) > 0.01 {
			t.Fatalf("dlnaSeekPos after CE#6 stale-track rejection = %v, want 0.10 (synced to Track B 00:01:00/00:10:00)", gotPos)
		}
	})
}
