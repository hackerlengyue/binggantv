//go:build linux || windows

package mpvbackend

import (
	"image"
	"slices"
	"sync"
	"sync/atomic"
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

func TestPollStatsClampsNegativeAndOutOfRangeTelemetry(t *testing.T) {
	props := map[string][]byte{
		"playlist-playing-pos":       cString("0"),
		"width":                      cString("1280"),
		"height":                     cString("720"),
		"time-pos":                   cString("-1.25"),
		"duration":                   cString("-5"),
		"cache-buffering-state":      cString("145"),
		"estimated-vf-fps":           cString("-24"),
		"frame-drop-count":           cString("-3"),
		"audio-params/channel-count": cString("-2"),
		"audio-params/samplerate":    cString("-48000"),
	}
	b := &Backend{
		handle: 1,
		lib: &mpvLib{
			command:           func(uintptr, **byte) int32 { return 0 },
			setPropertyString: func(uintptr, *byte, *byte) int32 { return 0 },
			getPropertyString: func(_ uintptr, key *byte) unsafe.Pointer {
				if v := props[goStringFromC(unsafe.Pointer(key))]; v != nil {
					return unsafe.Pointer(&v[0])
				}
				return nil
			},
			free: func(unsafe.Pointer) {},
		},
	}
	if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/live.m3u8"}); err != nil {
		t.Fatal(err)
	}
	b.pollStats()
	snap := b.Snapshot()
	if snap.PositionSec != 0 || snap.DurationSec != 0 || snap.FPS != 0 ||
		snap.BufferingProgress != 100 || snap.DroppedFrames != 0 ||
		snap.AudioChannels != 0 || snap.AudioSampleRate != 0 {
		t.Fatalf("unclamped telemetry in snapshot: %+v", snap)
	}
	props["cache-buffering-state"] = cString("-10")
	b.pollStats()
	if got := b.Snapshot().BufferingProgress; got != 0 {
		t.Fatalf("negative BufferingProgress = %v, want 0", got)
	}
}

// pollLoopProps is a thread-safe simulated libmpv property store for the stats
// loop. It counts full property reads so a test can prove a parked loop does no
// work, and it captures the native wakeup cookie so event-driven resumes can be
// injected deterministically.
type pollLoopProps struct {
	mu     sync.Mutex
	values map[string]string
	reads  int
	events []*mpvEvent
	wakeID uintptr
}

func newPollLoopProps(values map[string]string) *pollLoopProps {
	store := make(map[string]string, len(values))
	for name, value := range values {
		store[name] = value
	}
	return &pollLoopProps{values: store}
}

func (p *pollLoopProps) set(name, value string) {
	p.mu.Lock()
	p.values[name] = value
	p.mu.Unlock()
}

func (p *pollLoopProps) readCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reads
}

func (p *pollLoopProps) setWakeID(id uintptr) {
	p.mu.Lock()
	p.wakeID = id
	p.mu.Unlock()
}

func (p *pollLoopProps) wake() uintptr {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.wakeID
}

func (p *pollLoopProps) pushEvent(event *mpvEvent) {
	p.mu.Lock()
	p.events = append(p.events, event)
	p.mu.Unlock()
}

func (p *pollLoopProps) popEvent() *mpvEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.events) == 0 {
		return nil
	}
	event := p.events[0]
	p.events = p.events[1:]
	return event
}

func (p *pollLoopProps) lib() *mpvLib {
	return &mpvLib{
		command: func(uintptr, **byte) int32 { return 0 },
		setPropertyString: func(_ uintptr, name, value *byte) int32 {
			p.set(goStringFromC(unsafe.Pointer(name)), goStringFromC(unsafe.Pointer(value)))
			return 0
		},
		getPropertyString: func(_ uintptr, name *byte) unsafe.Pointer {
			key := goStringFromC(unsafe.Pointer(name))
			p.mu.Lock()
			p.reads++
			value, ok := p.values[key]
			p.mu.Unlock()
			if !ok {
				return nil
			}
			buf := cString(value)
			return unsafe.Pointer(&buf[0])
		},
		free:              func(unsafe.Pointer) {},
		setWakeupCallback: func(_ uintptr, _ uintptr, id uintptr) { p.setWakeID(id) },
		waitEvent: func(uintptr, float64) unsafe.Pointer {
			if event := p.popEvent(); event != nil {
				return unsafe.Pointer(event)
			}
			return nil
		},
		observeProperty: func(uintptr, uint64, *byte, int32) int32 { return 0 },
	}
}

func newStatsLoopBackend(lib *mpvLib) *Backend {
	return &Backend{
		handle:        1,
		lib:           lib,
		listeners:     make(map[uint64]func(player.BackendSnapshot)),
		snapshot:      player.BackendSnapshot{State: "idle", ActiveEngine: player.EngineMPV},
		renderWake:    make(chan struct{}, 1),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
		notifyCh:      make(chan struct{}, 1),
		frameNotifyCh: make(chan struct{}, 1),
		pollWake:      make(chan struct{}, 1),
	}
}

func startStatsLoop(t *testing.T, b *Backend) *atomic.Int64 {
	t.Helper()
	ready := make(chan struct{})
	go b.pollLoop(ready)
	<-ready
	go b.notifyLoop()
	var emitted atomic.Int64
	b.OnUpdate(func(player.BackendSnapshot) { emitted.Add(1) })
	return &emitted
}

// TestSettledSnapshotsAreDeduplicated covers the notification half of the idle
// fix: an unchanged settled snapshot must not wake the UI again, while changed
// values, track slices and active states still publish.
func TestSettledSnapshotsAreDeduplicated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &Backend{
			notifyCh:      make(chan struct{}, 1),
			stopCh:        make(chan struct{}),
			listeners:     make(map[uint64]func(player.BackendSnapshot)),
			snapshot:      player.BackendSnapshot{State: "paused", ActiveEngine: player.EngineMPV, PositionSec: 12},
			frameNotifyCh: make(chan struct{}, 1),
		}
		defer close(b.stopCh)
		go b.notifyLoop()
		var emitted atomic.Int64
		b.OnUpdate(func(player.BackendSnapshot) { emitted.Add(1) })
		emit := func() {
			b.emitSnapshot()
			synctest.Wait()
		}

		emit()
		if got := emitted.Load(); got != 1 {
			t.Fatalf("first settled emission = %d, want 1", got)
		}
		emit()
		if got := emitted.Load(); got != 1 {
			t.Fatalf("identical paused snapshot emitted %d times, want 1", got)
		}

		b.mu.Lock()
		b.snapshot.PositionSec = 13
		b.mu.Unlock()
		emit()
		if got := emitted.Load(); got != 2 {
			t.Fatalf("changed position emission = %d, want 2", got)
		}

		b.mu.Lock()
		b.snapshot.AudioTracks = []player.BackendTrack{{ID: 1, Name: "main"}}
		b.mu.Unlock()
		emit()
		b.mu.Lock()
		// A fresh slice with equal contents must compare equal.
		b.snapshot.AudioTracks = []player.BackendTrack{{ID: 1, Name: "main"}}
		b.mu.Unlock()
		emit()
		if got := emitted.Load(); got != 3 {
			t.Fatalf("equal track slices emitted %d times, want 3", got)
		}

		// Active states are never deduplicated: every poll is a fresh frame.
		b.mu.Lock()
		b.snapshot.State = "playing"
		b.mu.Unlock()
		emit()
		emit()
		if got := emitted.Load(); got != 5 {
			t.Fatalf("active-state emissions = %d, want 5", got)
		}
	})
}

// TestSettledPollingParksAndResumesOnWake covers the polling half of the idle
// fix with the simulated libmpv backend: paused, ended and failed states stop
// full property reads and duplicate notifications, while a resume, seek, event
// or new open samples immediately and restarts the periodic cadence.
func TestSettledPollingParksAndResumesOnWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		props := newPollLoopProps(map[string]string{
			"playlist-playing-pos": "0",
			"width":                "1280",
			"height":               "720",
			"pause":                "yes",
			"time-pos":             "5",
			"duration":             "300",
			"core-idle":            "no",
			"audio-codec-name":     "aac",
		})
		b := newStatsLoopBackend(props.lib())
		defer close(b.stopCh)
		emitted := startStatsLoop(t, b)

		if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/live.m3u8", TimeoutSec: 60}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if snap := b.Snapshot(); snap.State != "paused" || snap.PositionSec != 5 {
			t.Fatalf("settled paused snapshot = %+v", snap)
		}

		settledEmits := emitted.Load()
		settledReads := props.readCount()
		time.Sleep(4 * statsTickInterval)
		synctest.Wait()
		if got := props.readCount(); got != settledReads {
			t.Fatalf("parked paused poll read %d properties, want %d", got, settledReads)
		}
		if got := emitted.Load(); got != settledEmits {
			t.Fatalf("parked paused poll emitted %d extra snapshots", got-settledEmits)
		}
		// A command wake samples but an identical snapshot stays quiet.
		b.wakePoll()
		synctest.Wait()
		if got := emitted.Load(); got != settledEmits {
			t.Fatalf("identical paused wake emitted %d extra snapshots", got-settledEmits)
		}

		// Resume: Play changes the pause property and wakes the parked loop.
		props.set("pause", "no")
		b.Play()
		synctest.Wait()
		if snap := b.Snapshot(); snap.State != "playing" {
			t.Fatalf("resume state = %q, want playing", snap.State)
		}
		resumed := emitted.Load()
		if resumed <= settledEmits {
			t.Fatal("resume did not emit a fresh snapshot")
		}
		props.set("time-pos", "6")
		time.Sleep(statsTickInterval)
		synctest.Wait()
		if got := b.Snapshot().PositionSec; got != 6 {
			t.Fatalf("resumed position = %v, want 6 (stats timer did not re-arm)", got)
		}

		// Pause parks again, including the notification channel.
		b.Pause()
		synctest.Wait()
		if snap := b.Snapshot(); snap.State != "paused" {
			t.Fatalf("pause state = %q, want paused", snap.State)
		}
		pausedEmits := emitted.Load()
		pausedReads := props.readCount()
		time.Sleep(4 * statsTickInterval)
		synctest.Wait()
		if got := props.readCount(); got != pausedReads {
			t.Fatalf("re-paused poll read %d properties, want %d", got, pausedReads)
		}
		if got := emitted.Load(); got != pausedEmits {
			t.Fatalf("re-paused poll emitted %d extra snapshots", got-pausedEmits)
		}

		// Seek while paused samples once through the command wake, then parks.
		props.set("time-pos", "42")
		b.Seek(42)
		synctest.Wait()
		if got := b.Snapshot().PositionSec; got != 42 {
			t.Fatalf("seek position = %v, want 42", got)
		}
		if emitted.Load() <= pausedEmits {
			t.Fatal("seek did not emit a fresh snapshot")
		}
		seekReads := props.readCount()
		time.Sleep(4 * statsTickInterval)
		synctest.Wait()
		if got := props.readCount(); got != seekReads {
			t.Fatalf("paused seek kept reading properties (%d, want %d)", got, seekReads)
		}

		// Opening a new file while paused resumes polling immediately.
		props.set("pause", "no")
		props.set("time-pos", "0")
		if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/next.m3u8", TimeoutSec: 60, AutoPlay: true}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if snap := b.Snapshot(); snap.State != "playing" {
			t.Fatalf("reopen state = %q, want playing", snap.State)
		}
		props.set("time-pos", "1")
		time.Sleep(statsTickInterval)
		synctest.Wait()
		if got := b.Snapshot().PositionSec; got != 1 {
			t.Fatalf("reopened position = %v, want 1 (stats timer did not re-arm)", got)
		}

		// An event reaches a parked ended loop and parks it again.
		props.set("eof-reached", "yes")
		props.set("time-pos", "300")
		props.pushEvent(&mpvEvent{eventID: mpvEventIDFileLoaded})
		dispatchMPVWakeup(props.wake())
		synctest.Wait()
		if snap := b.Snapshot(); snap.State != "ended" {
			t.Fatalf("EOF state = %q, want ended", snap.State)
		}
		endedEmits := emitted.Load()
		endedReads := props.readCount()
		time.Sleep(4 * statsTickInterval)
		synctest.Wait()
		if got := props.readCount(); got != endedReads {
			t.Fatalf("parked ended poll read %d properties, want %d", got, endedReads)
		}
		if got := emitted.Load(); got != endedEmits {
			t.Fatalf("parked ended poll emitted %d extra snapshots", got-endedEmits)
		}
		// A spurious wakeup with no event must not read or emit.
		dispatchMPVWakeup(props.wake())
		synctest.Wait()
		if got := props.readCount(); got != endedReads {
			t.Fatalf("spurious ended wakeup read %d properties, want %d", got, endedReads)
		}
		if got := emitted.Load(); got != endedEmits {
			t.Fatalf("spurious ended wakeup emitted %d extra snapshots", got-endedEmits)
		}

		// Seeking out of ended resumes the cadence.
		props.set("eof-reached", "no")
		props.set("time-pos", "10")
		b.Seek(10)
		synctest.Wait()
		if snap := b.Snapshot(); snap.State != "playing" || snap.PositionSec != 10 {
			t.Fatalf("seek out of ended snapshot = %+v", snap)
		}
		props.set("time-pos", "11")
		time.Sleep(statsTickInterval)
		synctest.Wait()
		if got := b.Snapshot().PositionSec; got != 11 {
			t.Fatalf("position after ended seek = %v, want 11", got)
		}
	})
}

// TestFailedPollingParksAndNewOpenResumes verifies that a rejected load stops
// the periodic cadence and that a later successful open samples immediately.
func TestFailedPollingParksAndNewOpenResumes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		props := newPollLoopProps(map[string]string{
			"playlist-playing-pos": "0",
			"width":                "1280",
			"height":               "720",
			"pause":                "no",
			"time-pos":             "0",
			"duration":             "300",
			"core-idle":            "no",
		})
		var reject atomic.Bool
		reject.Store(true)
		lib := props.lib()
		lib.command = func(uintptr, **byte) int32 {
			if reject.Load() {
				return -1
			}
			return 0
		}
		b := newStatsLoopBackend(lib)
		defer close(b.stopCh)
		emitted := startStatsLoop(t, b)

		if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/bad.m3u8", TimeoutSec: 60}); err == nil {
			t.Fatal("rejected loadfile did not return an error")
		}
		synctest.Wait()
		if snap := b.Snapshot(); snap.State != "failed" {
			t.Fatalf("rejected load state = %q, want failed", snap.State)
		}
		failedEmits := emitted.Load()
		failedReads := props.readCount()
		time.Sleep(4 * statsTickInterval)
		synctest.Wait()
		if got := props.readCount(); got != failedReads {
			t.Fatalf("parked failed poll read %d properties, want %d", got, failedReads)
		}
		if got := emitted.Load(); got != failedEmits {
			t.Fatalf("parked failed poll emitted %d extra snapshots", got-failedEmits)
		}

		reject.Store(false)
		if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/good.m3u8", TimeoutSec: 60, AutoPlay: true}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if snap := b.Snapshot(); snap.State != "playing" {
			t.Fatalf("recovered load state = %q, want playing", snap.State)
		}
		props.set("time-pos", "2")
		time.Sleep(statsTickInterval)
		synctest.Wait()
		if got := b.Snapshot().PositionSec; got != 2 {
			t.Fatalf("recovered position = %v, want 2 (stats timer did not re-arm)", got)
		}
	})
}

func TestConsecutiveRejectedOpensNotifyAfterLoading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		secondLoadStarted := make(chan struct{})
		rejectSecondLoad := make(chan struct{})
		defer close(rejectSecondLoad)
		lib := newPollLoopProps(nil).lib()
		b := newStatsLoopBackend(lib)
		defer close(b.stopCh)
		var states []string
		b.OnUpdate(func(snap player.BackendSnapshot) { states = append(states, snap.State) })
		req := player.BackendOpenRequest{URL: "https://example.test/rejected.m3u8"}

		lib.command = func(uintptr, **byte) int32 { return -1 }
		if err := b.Open(req); err == nil {
			t.Fatal("first open did not return a loadfile error")
		}
		// Leave the notification queued until the next open is in loading.
		lib.command = func(uintptr, **byte) int32 {
			close(secondLoadStarted)
			<-rejectSecondLoad
			return -1
		}
		secondResult := make(chan error, 1)
		go func() { secondResult <- b.Open(req) }()
		<-secondLoadStarted
		go b.notifyLoop()
		synctest.Wait()
		if want := []string{"loading"}; !slices.Equal(states, want) {
			t.Fatalf("listener states before second rejection = %v, want %v", states, want)
		}

		rejectSecondLoad <- struct{}{}
		if err := <-secondResult; err == nil {
			t.Fatal("second open did not return a loadfile error")
		}
		synctest.Wait()
		if want := []string{"loading", "failed"}; !slices.Equal(states, want) {
			t.Fatalf("listener states after second rejection = %v, want %v", states, want)
		}
	})
}

func TestPausedTrackSelectionRefreshesWithoutObservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		props := newPollLoopProps(map[string]string{
			"playlist-playing-pos": "0",
			"width":                "1280",
			"height":               "720",
			"core-idle":            "no",
			"track-list":           `[{"id":1,"type":"audio","selected":true},{"id":2,"type":"sub"}]`,
		})
		lib := props.lib()
		lib.observeProperty = func(_ uintptr, _ uint64, name *byte, _ int32) int32 {
			if goStringFromC(unsafe.Pointer(name)) == "track-list" {
				return -1
			}
			return 0
		}
		b := newStatsLoopBackend(lib)
		defer close(b.stopCh)
		var latest player.BackendSnapshot
		b.OnUpdate(func(snap player.BackendSnapshot) { latest = snap })
		startStatsLoop(t, b)
		if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/stream"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		assertSelection := func(audio, subtitle bool) {
			t.Helper()
			if latest.State != "paused" || len(latest.AudioTracks) != 1 || len(latest.SubtitleTracks) != 1 ||
				latest.AudioTracks[0].Selected != audio || latest.SubtitleTracks[0].Selected != subtitle {
				t.Fatalf("listener state = %q, audio = %+v, subtitles = %+v, want paused with audio selected = %t, subtitle selected = %t",
					latest.State, latest.AudioTracks, latest.SubtitleTracks, audio, subtitle)
			}
		}
		assertSelection(true, false)

		reads := props.readCount()
		time.Sleep(2 * statsTickInterval)
		synctest.Wait()
		if got := props.readCount(); got != reads {
			t.Fatalf("paused loop read %d extra properties before track selection", got-reads)
		}

		// The mock reflects mpv's selections without producing a property event.
		props.set("track-list", `[{"id":1,"type":"audio"},{"id":2,"type":"sub"}]`)
		b.SelectAudioTrack(-1)
		synctest.Wait()
		assertSelection(false, false)

		props.set("track-list", `[{"id":1,"type":"audio"},{"id":2,"type":"sub","selected":true}]`)
		b.SelectSubtitleTrack(2)
		synctest.Wait()
		assertSelection(false, true)
	})
}
