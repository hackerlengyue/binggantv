package main

import (
	"image"
	"image/color"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/player"
)

// recordingSuspendNativeSurface counts transport commands on a native backend
// so tests can prove suspend issues Pause() and never Play() or Seek().
type recordingSuspendNativeSurface struct {
	*fakeNativePlayerSurface
	recMu      sync.Mutex
	playCalls  int
	pauseCalls int
	seekCalls  int
}

func newRecordingSuspendNativeSurface(kind string) *recordingSuspendNativeSurface {
	return &recordingSuspendNativeSurface{
		fakeNativePlayerSurface: newFakeNativePlayerSurface(kind),
	}
}

func (r *recordingSuspendNativeSurface) Play() {
	r.recMu.Lock()
	r.playCalls++
	r.recMu.Unlock()
	r.fakeNativePlayerSurface.Play()
}

func (r *recordingSuspendNativeSurface) Pause() {
	r.recMu.Lock()
	r.pauseCalls++
	r.recMu.Unlock()
	r.fakeNativePlayerSurface.Pause()
}

func (r *recordingSuspendNativeSurface) Seek(posSec float64) {
	r.recMu.Lock()
	r.seekCalls++
	r.recMu.Unlock()
	r.fakeNativePlayerSurface.Seek(posSec)
}

func (r *recordingSuspendNativeSurface) counts() (play, pause, seek int) {
	r.recMu.Lock()
	defer r.recMu.Unlock()
	return r.playCalls, r.pauseCalls, r.seekCalls
}

// liveEOFSuspendTestDecoder models a built-in ui.VideoPlayer live stream
// (Duration() == 0) that reaches EOF right before system suspend, while
// recording any unexpected Seek or Rewind calls.
type liveEOFSuspendTestDecoder struct {
	mu          sync.Mutex
	sent        bool
	seekCalls   int
	rewindCalls int
}

func (d *liveEOFSuspendTestDecoder) Duration() time.Duration { return 0 }

func (d *liveEOFSuspendTestDecoder) Rewind() error {
	d.mu.Lock()
	d.rewindCalls++
	d.sent = false
	d.mu.Unlock()
	return nil
}

func (d *liveEOFSuspendTestDecoder) Seek(pos time.Duration) (time.Duration, error) {
	d.mu.Lock()
	d.seekCalls++
	d.sent = false
	d.mu.Unlock()
	return 0, nil
}

func (d *liveEOFSuspendTestDecoder) Next() (ui.VideoFrame, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sent {
		return ui.VideoFrame{}, io.EOF
	}
	d.sent = true
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 60, G: 180, B: 240, A: 255})
	return ui.VideoFrame{Image: img, Duration: 100 * time.Millisecond}, nil
}

func (d *liveEOFSuspendTestDecoder) resetCounts() {
	d.mu.Lock()
	d.seekCalls = 0
	d.rewindCalls = 0
	d.mu.Unlock()
}

func (d *liveEOFSuspendTestDecoder) seekAndRewindCounts() (seeks, rewinds int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.seekCalls, d.rewindCalls
}

func driveLiveVideoPlayerToEOF(t *testing.T, vp *ui.VideoPlayer, dec *liveEOFSuspendTestDecoder) {
	t.Helper()
	vp.Play()
	vp.Seek(time.Second)
	if !vp.Ended() {
		t.Fatalf("live VideoPlayer did not reach Ended() synchronously (playing=%v)", vp.Playing())
	}
	dec.resetCounts()
}

func TestDesktopMediaPowerLiveEOFBeforeSuspendReconnectsOnWakeNative(t *testing.T) {
	for _, kind := range []string{backendKindAppleplayer, backendKindLibmpv} {
		t.Run(kind, func(t *testing.T) {
			a, system := newDesktopMediaPowerTestApp(t)
			openDesktopMediaPowerTestChannel(a, true)

			reqID := a.player.loadReqID
			surf := newRecordingSuspendNativeSurface(kind)
			a.player.nativeActive = true
			a.player.nativeSurf = surf
			a.applyNativeSnapshot(surf, reqID, player.BackendSnapshot{State: "playing"})

			// Live decoder hits EOF right before system sleep while play intent is still true.
			a.applyNativeSnapshot(surf, reqID, player.BackendSnapshot{State: "ended"})
			if !a.player.playing || !a.activePlayerEnded() || a.player.loadErr != "" {
				t.Fatalf("pre-suspend setup unexpected: playing=%v ended=%v loadErr=%q",
					a.player.playing, a.activePlayerEnded(), a.player.loadErr)
			}

			system.suspend()

			playCalls, pauseCalls, seekCalls := surf.counts()
			if playCalls != 0 || seekCalls != 0 {
				t.Fatalf("suspend at live EOF must never call Play or Seek; got play=%d seek=%d pause=%d",
					playCalls, seekCalls, pauseCalls)
			}
			if pauseCalls != 1 {
				t.Fatalf("suspend at live EOF expected 1 Pause call, got %d", pauseCalls)
			}
			if a.player.playing {
				t.Fatal("suspend at live EOF left a.player.playing == true")
			}
			if a.player.loadReqID != reqID {
				t.Fatalf("suspend changed loadReqID from %d to %d", reqID, a.player.loadReqID)
			}
			if a.playerExtra().libmpvReplayPendingReqID != 0 {
				t.Fatalf("suspend unexpectedly armed libmpv replay pending reqID=%d", a.playerExtra().libmpvReplayPendingReqID)
			}
			state := a.desktopMediaPower()
			if state.resume == nil || state.resume.loadReqID != reqID {
				t.Fatalf("suspend did not retain wake resume intent for loadReqID=%d: %+v", reqID, state.resume)
			}

			// Wake schedules the delayed reconnect without immediately reloading.
			system.resume()
			if system.resumeTimer == nil || system.resumeDelay != 800*time.Millisecond {
				t.Fatalf("wake did not arm 800ms reconnect timer: timer=%v delay=%v", system.resumeTimer != nil, system.resumeDelay)
			}
			if a.player.loadReqID != reqID || a.player.playing {
				t.Fatalf("wake reloaded before settle delay: loadReqID=%d playing=%v", a.player.loadReqID, a.player.playing)
			}

			// Firing the timer triggers exactly ONE fresh load.
			fire := system.resumeTimer
			fire()
			if a.player.loadReqID != reqID+1 {
				t.Fatalf("wake reconnect expected exactly 1 fresh load (reqID=%d), got %d", reqID+1, a.player.loadReqID)
			}
			if !a.player.playing {
				t.Fatal("wake reconnect did not restore play intent")
			}
			if state.resume != nil {
				t.Fatalf("wake reconnect did not clear resume state: %+v", state.resume)
			}

			// Re-invoking the same timer callback must be a no-op (still 1 fresh load).
			fire()
			if a.player.loadReqID != reqID+1 {
				t.Fatalf("duplicate wake timer callback triggered extra load: got %d want %d", a.player.loadReqID, reqID+1)
			}
		})
	}
}

func TestDesktopMediaPowerLiveEOFBeforeSuspendReconnectsOnWakeVideoPlayer(t *testing.T) {
	a, system := newDesktopMediaPowerTestApp(t)
	openDesktopMediaPowerTestChannel(a, true)

	reqID := a.player.loadReqID
	dec := &liveEOFSuspendTestDecoder{}
	vp, err := ui.NewVideoPlayer(dec)
	if err != nil {
		t.Fatalf("ui.NewVideoPlayer: %v", err)
	}
	t.Cleanup(vp.Close)

	a.player.video = vp
	a.player.videoReqID = reqID
	driveLiveVideoPlayerToEOF(t, vp, dec)

	if !a.player.playing || !a.activePlayerEnded() || a.player.loadErr != "" {
		t.Fatalf("pre-suspend VideoPlayer setup unexpected: playing=%v ended=%v loadErr=%q",
			a.player.playing, a.activePlayerEnded(), a.player.loadErr)
	}

	system.suspend()

	seeks, rewinds := dec.seekAndRewindCounts()
	if seeks != 0 || rewinds != 0 {
		t.Fatalf("suspend on ended live VideoPlayer must never Seek/Rewind; got seeks=%d rewinds=%d", seeks, rewinds)
	}
	if vp.Playing() || !vp.Ended() {
		t.Fatalf("suspend on ended live VideoPlayer called Play() instead of Pause() (playing=%v ended=%v)", vp.Playing(), vp.Ended())
	}
	if a.player.playing {
		t.Fatal("suspend on ended live VideoPlayer left a.player.playing == true")
	}
	if a.player.loadReqID != reqID {
		t.Fatalf("suspend changed loadReqID from %d to %d", reqID, a.player.loadReqID)
	}
	state := a.desktopMediaPower()
	if state.resume == nil || state.resume.loadReqID != reqID {
		t.Fatalf("suspend did not retain wake resume intent for VideoPlayer loadReqID=%d: %+v", reqID, state.resume)
	}

	system.resume()
	if system.resumeTimer == nil || system.resumeDelay != 800*time.Millisecond {
		t.Fatalf("wake did not arm 800ms reconnect timer for VideoPlayer: timer=%v delay=%v", system.resumeTimer != nil, system.resumeDelay)
	}
	if a.player.loadReqID != reqID || a.player.playing {
		t.Fatalf("wake reloaded VideoPlayer before settle delay: loadReqID=%d playing=%v", a.player.loadReqID, a.player.playing)
	}

	fire := system.resumeTimer
	fire()
	if a.player.loadReqID != reqID+1 {
		t.Fatalf("wake reconnect expected exactly 1 fresh load (reqID=%d), got %d", reqID+1, a.player.loadReqID)
	}
	if !a.player.playing {
		t.Fatal("wake reconnect did not restore play intent for VideoPlayer")
	}
	if state.resume != nil {
		t.Fatalf("wake reconnect did not clear resume state: %+v", state.resume)
	}

	// Re-firing stale callback must not start a second load.
	fire()
	if a.player.loadReqID != reqID+1 {
		t.Fatalf("duplicate wake callback triggered extra VideoPlayer load: got %d want %d", a.player.loadReqID, reqID+1)
	}
}

func TestDesktopMediaPowerLiveEOFSuspendRespectsManualPauseCloseAndSwitch(t *testing.T) {
	t.Run("manual_pause_before_suspend_does_not_reconnect", func(t *testing.T) {
		a, system := newDesktopMediaPowerTestApp(t)
		openDesktopMediaPowerTestChannel(a, true)

		reqID := a.player.loadReqID
		surf := newRecordingSuspendNativeSurface(backendKindAppleplayer)
		a.player.nativeActive = true
		a.player.nativeSurf = surf
		a.applyNativeSnapshot(surf, reqID, player.BackendSnapshot{State: "ended"})
		a.setPlayerPlaying(false)

		system.suspend()
		system.resume()

		if system.resumeTimer != nil {
			t.Fatal("manually paused session armed a wake reconnect timer")
		}
		if a.player.playing || a.player.loadReqID != reqID {
			t.Fatalf("manually paused session unexpectedly changed on wake: playing=%v reqID=%d want %d",
				a.player.playing, a.player.loadReqID, reqID)
		}
	})

	t.Run("close_during_suspend_cancels_wake_reconnect", func(t *testing.T) {
		a, system := newDesktopMediaPowerTestApp(t)
		openDesktopMediaPowerTestChannel(a, true)

		reqID := a.player.loadReqID
		surf := newRecordingSuspendNativeSurface(backendKindAppleplayer)
		a.player.nativeActive = true
		a.player.nativeSurf = surf
		a.applyNativeSnapshot(surf, reqID, player.BackendSnapshot{State: "ended"})

		system.suspend()
		a.closePlayerSession()
		closedReqID := a.player.loadReqID

		system.resume()
		if system.resumeTimer != nil {
			t.Fatal("closed session armed a wake reconnect timer")
		}
		if a.player.sessionActive || a.player.loadReqID != closedReqID {
			t.Fatalf("wake mutated closed session: active=%v reqID=%d want %d",
				a.player.sessionActive, a.player.loadReqID, closedReqID)
		}
	})

	t.Run("switch_channel_during_suspend_cancels_old_wake_reconnect", func(t *testing.T) {
		a, system := newDesktopMediaPowerTestApp(t)
		openDesktopMediaPowerTestChannel(a, true)

		reqID := a.player.loadReqID
		surf := newRecordingSuspendNativeSurface(backendKindLibmpv)
		a.player.nativeActive = true
		a.player.nativeSurf = surf
		a.applyNativeSnapshot(surf, reqID, player.BackendSnapshot{State: "ended"})

		system.suspend()
		a.switchPlayerChannel(1, false)
		switchedReqID := a.player.loadReqID
		if a.player.channel.Name() != "Second" {
			t.Fatalf("expected switched channel Second, got %q", a.player.channel.Name())
		}

		system.resume()
		if system.resumeTimer != nil {
			t.Fatal("switched channel retained stale wake reconnect timer from prior stream")
		}
		if a.player.loadReqID != switchedReqID || a.player.channel.Name() != "Second" {
			t.Fatalf("wake disrupted switched channel: name=%q reqID=%d want %d",
				a.player.channel.Name(), a.player.loadReqID, switchedReqID)
		}
	})
}
