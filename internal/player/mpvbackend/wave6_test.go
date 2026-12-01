//go:build linux || windows

package mpvbackend

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"binggantv/internal/player"
)

type fakeMPVEventQueue struct {
	mu     sync.Mutex
	events []*mpvEvent
	wakeID uintptr
}

func (q *fakeMPVEventQueue) setWakeupCallback(_, _, id uintptr) {
	q.mu.Lock()
	q.wakeID = id
	q.mu.Unlock()
}

func (q *fakeMPVEventQueue) push(event *mpvEvent, wake bool) {
	q.mu.Lock()
	q.events = append(q.events, event)
	id := q.wakeID
	q.mu.Unlock()
	if wake && id != 0 {
		dispatchMPVWakeup(id)
	}
}

func (q *fakeMPVEventQueue) endFile(id int64, reason, code int32, wake bool) {
	end := &mpvEventEndFile{reason: reason, err: code, playlistEntryID: id}
	q.push(&mpvEvent{eventID: mpvEventIDEndFile, data: unsafe.Pointer(end)}, wake)
}

func (q *fakeMPVEventQueue) waitEvent(uintptr, float64) unsafe.Pointer {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.events) == 0 {
		return nil
	}
	event := q.events[0]
	q.events = q.events[1:]
	return unsafe.Pointer(event)
}

func wave6TestLib(q *fakeMPVEventQueue, props map[string][]byte) *mpvLib {
	return &mpvLib{
		create:            func() uintptr { return 1 },
		initialize:        func(uintptr) int32 { return 0 },
		terminateDestroy:  func(uintptr) {},
		setOptionString:   func(uintptr, *byte, *byte) int32 { return 0 },
		setPropertyString: func(uintptr, *byte, *byte) int32 { return 0 },
		getPropertyString: func(_ uintptr, name *byte) unsafe.Pointer {
			if value := props[goStringFromC(unsafe.Pointer(name))]; len(value) != 0 {
				return unsafe.Pointer(&value[0])
			}
			return nil
		},
		free:              func(unsafe.Pointer) {},
		command:           func(uintptr, **byte) int32 { return 0 },
		setWakeupCallback: q.setWakeupCallback,
		waitEvent:         q.waitEvent,
		renderContextCreate: func(ctx *uintptr, _ uintptr, _ unsafe.Pointer) int32 {
			*ctx = 1
			return 0
		},
		renderSetUpdateCallback: func(uintptr, uintptr, uintptr) {},
		renderContextFree:       func(uintptr) {},
	}
}

func wave6Open(t *testing.T, b *Backend) {
	t.Helper()
	if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/stream", TimeoutSec: 60}); err != nil {
		t.Fatal(err)
	}
}

func TestMPVOpenImmediatelyAfterNewReportsNativeError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const entryID = 42
		const nativeError = "unrecognized file format"
		q := &fakeMPVEventQueue{}
		lib := wave6TestLib(q, map[string][]byte{
			"idle-active": cString("yes"), "playlist-playing-pos": cString("-1"),
		})
		registering, allowRegistration := make(chan struct{}), make(chan struct{})
		lib.setWakeupCallback = func(ctx, callback, id uintptr) {
			if id != 0 {
				close(registering)
				<-allowRegistration
			}
			q.setWakeupCallback(ctx, callback, id)
		}
		errText := cString(nativeError)
		lib.errorString = func(int32) unsafe.Pointer { return unsafe.Pointer(&errText[0]) }

		key := cString("playlist_entry_id")
		value := mpvNode{format: mpvFormatInt64, u: entryID}
		keyPtr := &key[0]
		list := mpvNodeList{num: 1, keys: &keyPtr, values: &value}
		lib.commandRet = func(_ uintptr, _ **byte, result *mpvNode) int32 {
			result.format = mpvFormatNodeMap
			*(**mpvNodeList)(unsafe.Pointer(&result.u)) = &list
			q.endFile(entryID, mpvEndFileReasonError, -13, true)
			return 0
		}
		lib.freeNodeContents = func(*mpvNode) {}

		var b *Backend
		var openErr error
		opened := make(chan struct{})
		go func() {
			defer close(opened)
			b, openErr = newBackend(lib)
			if openErr == nil {
				openErr = b.Open(player.BackendOpenRequest{URL: "https://example.test/stream", TimeoutSec: 60})
			}
		}()
		<-registering
		synctest.Wait()
		returnedEarly := false
		select {
		case <-opened:
			returnedEarly = true
		default:
		}
		close(allowRegistration)
		<-opened
		if b != nil {
			defer b.Close()
		}
		if openErr != nil {
			t.Fatal(openErr)
		}
		if returnedEarly {
			t.Error("New returned and Open submitted loadfile before wakeup registration completed")
		}
		synctest.Wait()
		if snap := b.Snapshot(); snap.State != "failed" || snap.Error != nativeError {
			t.Errorf("snapshot = %+v, want failed with libmpv error %q before the first stats tick", snap, nativeError)
		}
	})
}

func TestMPVEventPollDrainsInitialAndMissedWakeups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := &fakeMPVEventQueue{}
		pending := func() int {
			q.mu.Lock()
			defer q.mu.Unlock()
			return len(q.events)
		}
		q.push(&mpvEvent{eventID: mpvEventIDFileLoaded}, false)
		b, err := newBackend(wave6TestLib(q, nil))
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		synctest.Wait()
		if got := pending(); got != 0 {
			t.Errorf("%d events queued before registration survived the initial drain", got)
		}

		q.push(&mpvEvent{eventID: mpvEventIDFileLoaded}, false)
		synctest.Wait()
		if got := pending(); got != 1 {
			t.Fatalf("found %d queued events before the first stats tick, want 1", got)
		}
		time.Sleep(statsTickInterval)
		synctest.Wait()
		if got := pending(); got != 0 {
			t.Errorf("%d queued events survived the stats tick", got)
		}
	})
}

func TestMPVAudioEOFEndsPlayback(t *testing.T) {
	q := &fakeMPVEventQueue{}
	props := map[string][]byte{
		"playlist-playing-pos": cString("0"),
		"audio-codec-name":     cString("aac"),
	}
	b := &Backend{handle: 1, lib: wave6TestLib(q, props)}
	b.loadFileWithEntryID = func(uintptr, string) (int64, int32) { return 42, 0 }
	wave6Open(t, b)
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "playing" || snap.AudioCodec != "aac" || snap.Width != 0 {
		t.Fatalf("expected pure audio playing, got %+v", snap)
	}

	props["idle-active"] = cString("yes")
	props["eof-reached"] = cString("no")
	props["playlist-playing-pos"] = cString("-1")
	q.endFile(42, mpvEndFileReasonEOF, 0, false)
	b.drainEvents()
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "ended" || snap.Error != "" {
		t.Fatalf("audio EOF snapshot = %+v, want ended without error", snap)
	}

	b.Seek(0)
	if b.endedEOF {
		t.Fatal("Seek retained the previous EOF")
	}
	// The stats poll can observe idle just before the terminal event arrives.
	b.pollStats()
	q.endFile(42, mpvEndFileReasonEOF, 0, false)
	b.drainEvents()
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "ended" || snap.Error != "" {
		t.Fatalf("late audio EOF snapshot = %+v, want ended without error", snap)
	}

	b.Stop()
	q.endFile(42, mpvEndFileReasonEOF, 0, false)
	b.drainEvents()
	if b.endedEOF || b.Snapshot().State != "idle" {
		t.Fatalf("Stop retained EOF or accepted a queued EOF: %+v", b.Snapshot())
	}
}

func TestMPVEmptyStreamEOFFailsBeforeLoadTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := &fakeMPVEventQueue{}
		b := &Backend{handle: 1, lib: wave6TestLib(q, map[string][]byte{
			"idle-active": cString("yes"), "playlist-playing-pos": cString("-1"),
		})}
		entryID := int64(40)
		b.loadFileWithEntryID = func(uintptr, string) (int64, int32) {
			entryID++
			return entryID, 0
		}

		wave6Open(t, b)
		wave6Open(t, b)
		q.endFile(41, mpvEndFileReasonEOF, 0, false)
		b.drainEvents()
		b.pollStats()
		if snap := b.Snapshot(); snap.State != "loading" || snap.Error != "" {
			t.Fatalf("replaced entry's EOF affected the new load: %+v", snap)
		}

		q.endFile(42, mpvEndFileReasonEOF, 0, false)
		b.drainEvents()
		b.pollStats()
		if snap := b.Snapshot(); snap.State != "failed" || snap.Error != loadFailureMessage {
			t.Fatalf("active empty stream snapshot = %+v, want immediate load failure", snap)
		}

		wave6Open(t, b)
		b.pollStats()
		if snap := b.Snapshot(); snap.State != "loading" || snap.Error != "" {
			t.Fatalf("EOF survived a new load: %+v", snap)
		}
	})
}

func TestMPVPlaybackControlsSerializeWithOpen(t *testing.T) {
	for _, tc := range []struct {
		name, property, want string
		autoPlay             bool
		set                  func(*Backend)
	}{
		{"play", "pause", "no", false, (*Backend).Play},
		{"pause", "pause", "yes", true, (*Backend).Pause},
		{"volume", "volume", "35.0", true, func(b *Backend) { b.SetVolume(0.35) }},
		{"mute", "mute", "yes", true, func(b *Backend) { b.SetMuted(true) }},
		{"speed", "speed", "1.500", true, func(b *Backend) { b.SetRate(1.5) }},
		{"audio-track", "aid", "2", true, func(b *Backend) { b.SelectAudioTrack(2) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := player.BackendOpenRequest{URL: "https://example.test/stream", AutoPlay: tc.autoPlay, Volume: 1, Rate: 1}
			firstOption := mediaOptions(req)[0].Name
			writingOptions, resumeOpen := make(chan struct{}), make(chan struct{})
			opened, set := make(chan error, 1), make(chan struct{})
			setterStarted := make(chan struct{})
			var mu sync.Mutex
			var lastValue string
			checkSetterLock := false
			b := &Backend{handle: 1, lib: wave6TestLib(&fakeMPVEventQueue{}, nil)}
			b.lib.setPropertyString = func(_ uintptr, key, value *byte) int32 {
				name := goStringFromC(unsafe.Pointer(key))
				if name == firstOption {
					close(writingOptions)
					<-resumeOpen
				}
				if name == tc.property {
					if checkSetterLock && b.openMu.TryLock() {
						b.openMu.Unlock()
						t.Error("control wrote its property without holding openMu")
					}
					mu.Lock()
					lastValue = goStringFromC(unsafe.Pointer(value))
					mu.Unlock()
				}
				return 0
			}
			go func() { opened <- b.Open(req) }()
			<-writingOptions
			go func() {
				close(setterStarted)
				tc.set(b)
				close(set)
			}()
			<-setterStarted
			close(resumeOpen)
			err := <-opened
			<-set
			if err != nil {
				t.Fatal(err)
			}
			if lastValue != tc.want {
				t.Errorf("final %s = %q, want control value %q", tc.property, lastValue, tc.want)
			}

			// With Open finished, only the setter can hold the lock. This
			// assertion also catches a missing lock if the scheduler happened
			// to run the concurrent write after Open wrote its default value.
			checkSetterLock = true
			tc.set(b)
		})
	}
}
