//go:build linux || windows

package mpvbackend

import (
	"image"
	"slices"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"binggantv/internal/player"
	"github.com/ebitengine/purego"
)

func TestReplacementSuppressesPreviousTelemetryAndDetectsIdleAfterBusy(t *testing.T) {
	props := map[string][]byte{}
	set := func(name, value string) { props[name] = cString(value) }
	b := &Backend{
		handle: 1,
		lib: &mpvLib{
			command:           func(uintptr, **byte) int32 { return 0 },
			setPropertyString: func(uintptr, *byte, *byte) int32 { return 0 },
			getPropertyString: func(_ uintptr, name *byte) unsafe.Pointer {
				if value := props[goStringFromC(unsafe.Pointer(name))]; value != nil {
					return unsafe.Pointer(&value[0])
				}
				return nil
			},
			free: func(unsafe.Pointer) {},
		},
	}

	req := player.BackendOpenRequest{URL: "https://example.test/stream", TimeoutSec: 60}
	if err := b.Open(req); err != nil {
		t.Fatal(err)
	}
	set("playlist-playing-pos", "0")
	set("width", "1280")
	set("height", "720")
	set("time-pos", "5")
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "playing" || snap.Width != 1280 || snap.PositionSec != 5 {
		t.Fatalf("active load snapshot = %+v", snap)
	}
	frame := image.NewRGBA(image.Rect(0, 0, 16, 16))
	before := b.loadSeq
	b.publishFrame(frame, before)
	if b.Bitmap() == nil {
		t.Fatal("active load did not publish a bitmap")
	}

	// Reload the same URL. mpv removes the old playlist entry right away,
	// but can still report that file's dimensions, position and EOF.
	if err := b.Open(req); err != nil {
		t.Fatal(err)
	}
	set("playlist-playing-pos", "-1")
	set("eof-reached", "yes")
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "loading" || snap.Width != 0 || snap.PositionSec != 0 || snap.Error != "" {
		t.Fatalf("previous load leaked into replacement snapshot %+v", snap)
	}
	b.publishFrame(frame, before)
	b.publishFrame(frame, b.loadSeq)
	if b.Bitmap() != nil {
		t.Fatal("previous load's bitmap survived the replacement")
	}

	set("playlist-playing-pos", "0")
	set("eof-reached", "no")
	set("core-idle", "yes")
	for _, name := range []string{"width", "height", "time-pos"} {
		delete(props, name)
	}
	b.pollStats()
	if !b.sawBusy || b.everStarted || b.Snapshot().State != "loading" {
		t.Fatalf("busy load: sawBusy=%v, everStarted=%v, state=%s", b.sawBusy, b.everStarted, b.Snapshot().State)
	}
	set("playlist-playing-pos", "-1")
	set("idle-active", "yes")
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "failed" || snap.Error == "" {
		t.Fatalf("load that returned to idle should fail before its timeout: %+v", snap)
	}
}

func TestPollStatsCountsNetworkIOAcrossSeeks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		props := map[string][]byte{}
		set := func(name, value string) { props[name] = cString(value) }
		b := &Backend{
			handle: 1,
			lib: &mpvLib{
				command:           func(uintptr, **byte) int32 { return 0 },
				setPropertyString: func(uintptr, *byte, *byte) int32 { return 0 },
				getPropertyString: func(_ uintptr, name *byte) unsafe.Pointer {
					if value := props[goStringFromC(unsafe.Pointer(name))]; value != nil {
						return unsafe.Pointer(&value[0])
					}
					return nil
				},
				free: func(unsafe.Pointer) {},
			},
		}
		for key, value := range map[string]string{
			"playlist-playing-pos": "0", "width": "1280", "height": "720",
			"duration": "3600", "time-pos": "10", "video-bitrate": "8000000",
			"file-size": "3600000000", "demuxer-cache-state/fw-bytes": "1000000",
			"cache-speed": "400000", "demuxer-via-network": "yes",
		} {
			set(key, value)
		}
		if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/video.mp4"}); err != nil {
			t.Fatal(err)
		}
		b.pollStats()
		time.Sleep(statsTickInterval)
		b.pollStats()
		if got := b.Snapshot().BytesRead; got != 100000 {
			t.Fatalf("one network I/O sample = %d bytes, want 100000", got)
		}
		set("time-pos", "1800")
		set("cache-speed", "0")
		time.Sleep(statsTickInterval)
		b.pollStats()
		if got := b.Snapshot().BytesRead; got != 100000 {
			t.Fatalf("seek to cached position changed network bytes to %d", got)
		}
		if err := b.Open(player.BackendOpenRequest{URL: "local-video.mp4"}); err != nil {
			t.Fatal(err)
		}
		set("demuxer-via-network", "no")
		set("cache-speed", "200000000")
		b.pollStats()
		time.Sleep(statsTickInterval)
		b.pollStats()
		if got := b.Snapshot().BytesRead; got != 0 {
			t.Fatalf("local file reads reported %d network bytes", got)
		}
	})
}

func TestFrameListenerCoalescesWhileBitmapIsPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const loadSeq uint64 = 1
		b := Backend{loadSeq: loadSeq, loadStarted: time.Now(), sawBusy: true, frameNotifyCh: make(chan struct{}, 1), stopCh: make(chan struct{})}
		defer close(b.stopCh)
		go b.notifyFrames()
		redraws := 0
		b.SetFrameListener(func() { redraws++ })
		first := image.NewRGBA(image.Rect(0, 0, 16, 16))
		second := image.NewRGBA(image.Rect(0, 0, 16, 16))

		b.publishFrame(first, loadSeq)
		b.publishFrame(second, loadSeq)
		synctest.Wait()
		if redraws != 1 || b.readyBuf != second {
			t.Fatalf("pending frames = %p, redraws = %d, want newest frame and one redraw", b.readyBuf, redraws)
		}
		if b.Bitmap() == nil || b.shownBuf != second {
			t.Fatal("UI did not receive the newest frame")
		}
		b.publishFrame(first, loadSeq)
		synctest.Wait()
		if redraws != 2 {
			t.Fatalf("redraws after consuming the previous frame = %d, want 2", redraws)
		}
	})
}

func TestCloseWhileFrameListenerIsBlocked(t *testing.T) {
	b := &Backend{
		frameNotifyCh: make(chan struct{}, 1), renderWake: make(chan struct{}, 1),
		handle: 1, stopCh: make(chan struct{}), doneCh: make(chan struct{}), renderDoneCh: make(chan struct{}),
		sawBusy: true, snapshot: player.BackendSnapshot{Width: 16, Height: 16},
		lib: &mpvLib{
			renderContextCreate: func(ctx *uintptr, _ uintptr, _ unsafe.Pointer) int32 { *ctx = 1; return 0 },
			renderContextUpdate: func(uintptr) uint64 { return mpvRenderUpdateFrame },
			renderContextRender: func(uintptr, unsafe.Pointer) int32 { return 0 },
			renderContextFree:   func(uintptr) {}, terminateDestroy: func(uintptr) {},
			renderSetUpdateCallback: func(_, cb, id uintptr) {
				if cb != 0 {
					dispatchMPVWakeup(id)
				}
			},
		},
	}
	entered, release := make(chan struct{}), make(chan struct{})
	b.SetFrameListener(func() { close(entered); <-release })
	close(b.doneCh) // No stats polling is needed for this fixed-size frame.
	ready := make(chan error, 1)
	go b.notifyFrames()
	go b.renderLoop(ready)
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		close(release)
		b.Close()
		t.Fatal("no frame notification")
	}
	closed := make(chan struct{})
	go func() { b.Close(); close(closed) }()
	select {
	case <-closed:
		close(release)
	case <-time.After(time.Second):
		close(release)
		<-closed
		t.Fatal("blocked frame listener prevented render-context shutdown")
	}
}

func TestInstallingFrameListenerSignalsPendingFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const loadSeq uint64 = 1
		b := Backend{sawBusy: true, loadSeq: loadSeq, loadStarted: time.Now(), frameNotifyCh: make(chan struct{}, 1), stopCh: make(chan struct{})}
		defer close(b.stopCh)
		go b.notifyFrames()
		b.publishFrame(image.NewRGBA(image.Rect(0, 0, 16, 16)), loadSeq)
		redraws := 0
		b.SetFrameListener(func() { redraws++ })
		synctest.Wait()
		if redraws != 1 {
			t.Fatalf("redraws for pending frame = %d, want 1", redraws)
		}
	})
}

func TestWakeupTrampolineSurvivesRepeatedRegistrations(t *testing.T) {
	var cb, id uintptr
	set := func(handle, fn, cookie uintptr) {
		if handle != 7 {
			t.Fatalf("wrong handle %d", handle)
		}
		cb, id = fn, cookie
	}
	wake := make(chan struct{}, 1)
	// Invoke the real native trampoline, including the Windows syscall ABI.
	var fire func(uintptr) uintptr
	purego.RegisterFunc(&fire, mpvWakeCallback())
	var previous uintptr
	for range 2048 {
		remove := registerMPVWakeup(set, 7, wake)
		if cb != mpvWakeCallback() || id == 0 || id == previous {
			t.Fatal("callback or cookie was not registered correctly")
		}
		fire(previous)
		if len(wake) != 0 {
			t.Fatal("retired registration signaled the new instance")
		}
		fire(id)
		fire(id)
		select {
		case <-wake:
		default:
			t.Fatal("missed native wakeup")
		}
		previous = id
		remove()
		if _, ok := wakeChannels.Load(previous); ok || cb != 0 || id != 0 {
			t.Fatal("registration survived cleanup")
		}
	}
}

func TestOpenPassesOneLiteralFileArgument(t *testing.T) {
	b := Backend{handle: 1, lib: &mpvLib{setPropertyString: func(uintptr, *byte, *byte) int32 { return 0 }}}
	const input = "file:///C:/片%20库/100%25%23%26.ts"
	want, err := player.ResolveMediaInput(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, useEntryID := range []bool{false, true} {
		var got []string
		b.lib.command = func(_ uintptr, argv **byte) int32 {
			for _, p := range unsafe.Slice(argv, 4) {
				if p == nil {
					break
				}
				got = append(got, goStringFromC(unsafe.Pointer(p)))
			}
			return 0
		}
		if useEntryID {
			b.loadFileWithEntryID = func(_ uintptr, path string) (int64, int32) {
				got = []string{"loadfile", path, "replace"}
				return 1, 0
			}
		}
		if err := b.Open(player.BackendOpenRequest{URL: input}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, []string{"loadfile", want, "replace"}) {
			t.Fatalf("entry ID=%v, command=%q", useEntryID, got)
		}
		got = nil
		if err := b.Open(player.BackendOpenRequest{URL: "file:///C:/bad%00name.ts"}); err == nil || got != nil {
			t.Fatalf("invalid input reached libmpv: %q, %v", got, err)
		}
	}
}

func TestStartupStatsWakeRendererAfterEarlyFrameNotification(t *testing.T) {
	props := map[string][]byte{"playlist-playing-pos": cString("0"), "width": cString("32"), "height": cString("16")}
	b := Backend{handle: 1, renderWake: make(chan struct{}, 1), loadSubmitted: true, loadStarted: time.Now(), lib: &mpvLib{
		getPropertyString: func(_ uintptr, key *byte) unsafe.Pointer {
			if v := props[goStringFromC(unsafe.Pointer(key))]; v != nil {
				return unsafe.Pointer(&v[0])
			}
			return nil
		},
		free: func(unsafe.Pointer) {},
	}}
	b.pollStats()
	select {
	case <-b.renderWake:
	default:
		t.Fatal("renderer remained asleep when dimensions became available")
	}
	b.pollStats()
	if len(b.renderWake) != 0 {
		t.Fatal("unchanged dimensions generated a spurious render wakeup")
	}
}
