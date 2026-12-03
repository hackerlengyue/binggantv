//go:build linux || windows

package mpvbackend

import (
	"runtime"
	"sync"
	"testing"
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

func wave3LaneIBackend(props map[string][]byte, entryID int64) (*Backend, *fakeMPVEventQueue) {
	q := &fakeMPVEventQueue{}
	b := &Backend{handle: 1, lib: wave6TestLib(q, props)}
	b.loadFileWithEntryID = func(uintptr, string) (int64, int32) { return entryID, 0 }
	return b, q
}

func TestPlaylistQueueOverflowRecoversFinalKeepOpenEOF(t *testing.T) {
	for _, native := range []bool{false, true} {
		name := "string property"
		if native {
			name = "native node property"
		}
		t.Run(name, func(t *testing.T) {
			props := map[string][]byte{
				"playlist":             cString(`[{"id":11,"current":true,"playing":true},{"id":12}]`),
				"playlist-playing-pos": cString("0"),
				"audio-codec-name":     cString("aac"),
			}
			b, queue := wave3LaneIBackend(props, 0)
			ids, playing := cString("id"), cString("playing")
			keys := [...]*byte{&ids[0], &playing[0]}
			values := [...][2]mpvNode{
				{{format: mpvFormatInt64, u: 11}, {format: mpvFormatFlag, u: 1}},
				{{format: mpvFormatInt64, u: 12}, {format: mpvFormatFlag}},
			}
			var lists [len(values)]mpvNodeList
			var entries [len(values)]mpvNode
			if native {
				for i := range values {
					lists[i] = mpvNodeList{num: 2, values: &values[i][0], keys: &keys[0]}
					entries[i].format = mpvFormatNodeMap
					*(**mpvNodeList)(unsafe.Pointer(&entries[i].u)) = &lists[i]
				}
				playlist := mpvNodeList{num: int32(len(entries)), values: &entries[0]}
				b.lib.getProperty = func(_ uintptr, name *byte, format int32, result *mpvNode) int32 {
					if got := goStringFromC(unsafe.Pointer(name)); got != "playlist" || format != mpvFormatNode {
						t.Fatalf("get_property(%q, %d), want playlist as node", got, format)
					}
					result.format = mpvFormatNodeArray
					*(**mpvNodeList)(unsafe.Pointer(&result.u)) = &playlist
					return 0
				}
				b.lib.freeNodeContents = func(*mpvNode) {}
			}

			wave6Open(t, b)
			b.pollStats()
			if snap := b.Snapshot(); snap.State != "playing" {
				t.Fatalf("snapshot before overflow: %s, want playing", snap.State)
			}

			// Overflow occurs while the first entry still has a sibling. The
			// transition loses END_FILE, START_FILE and FILE_LOADED.
			queue.push(&mpvEvent{eventID: mpvEventIDQueueOverflow}, false)
			b.drainEvents()
			props["eof-reached"] = cString("yes")
			props["pause"] = cString("yes")
			b.pollStats()
			if snap := b.Snapshot(); snap.State == "ended" {
				t.Fatal("first entry's EOF ended the playlist before its sibling played")
			}
			props["playlist"] = cString(`[{"id":11},{"id":12,"current":true,"playing":true}]`)
			props["playlist-playing-pos"] = cString("1")
			values[0][1].u, values[1][1].u = 0, 1
			for range 3 {
				b.pollStats()
			}
			runtime.KeepAlive(lists) // The node unions store these pointers as integers.
			if snap := b.Snapshot(); snap.State != "ended" || snap.Error != "" {
				t.Fatalf("final keep-open EOF after overflow: %s (error %q), tracked entries %v, want ended", snap.State, snap.Error, b.activePlaylistEntries)
			}
		})
	}
}

// A redirect that replaces entry 11 with entries 12 and 13 can be dropped by a
// queue overflow. Reconciling after the overflow must adopt the native
// playlist's playing entry and its successors so EOF on 12 keeps playback
// active while 13 is still queued, and only EOF on 13 ends the load.
func TestPlaylistQueueOverflowAdoptsDroppedRedirectSiblings(t *testing.T) {
	for _, native := range []bool{false, true} {
		name := "string property"
		if native {
			name = "native node property"
		}
		t.Run(name, func(t *testing.T) {
			props := map[string][]byte{
				"playlist":             cString(`[{"id":11,"current":true,"playing":true}]`),
				"playlist-playing-pos": cString("0"),
				"audio-codec-name":     cString("aac"),
			}
			b, queue := wave3LaneIBackend(props, 11)
			ids, playing := cString("id"), cString("playing")
			keys := [...]*byte{&ids[0], &playing[0]}
			values := [...][2]mpvNode{
				{{format: mpvFormatInt64, u: 11}, {format: mpvFormatFlag, u: 1}},
				{{format: mpvFormatInt64, u: 12}, {format: mpvFormatFlag, u: 1}},
				{{format: mpvFormatInt64, u: 13}, {format: mpvFormatFlag}},
			}
			var lists [len(values)]mpvNodeList
			var entries [len(values)]mpvNode
			var playlist mpvNodeList
			if native {
				for i := range values {
					lists[i] = mpvNodeList{num: 2, values: &values[i][0], keys: &keys[0]}
					entries[i].format = mpvFormatNodeMap
					*(**mpvNodeList)(unsafe.Pointer(&entries[i].u)) = &lists[i]
				}
				playlist = mpvNodeList{num: 1, values: &entries[0]}
				b.lib.getProperty = func(_ uintptr, name *byte, format int32, result *mpvNode) int32 {
					if got := goStringFromC(unsafe.Pointer(name)); got != "playlist" || format != mpvFormatNode {
						t.Fatalf("get_property(%q, %d), want playlist as node", got, format)
					}
					result.format = mpvFormatNodeArray
					*(**mpvNodeList)(unsafe.Pointer(&result.u)) = &playlist
					return 0
				}
				b.lib.freeNodeContents = func(*mpvNode) {}
			}

			wave6Open(t, b)
			b.pollStats()
			if snap := b.Snapshot(); snap.State != "playing" {
				t.Fatalf("snapshot before overflow: %s, want playing", snap.State)
			}

			// The redirect replaced 11 with 12 and 13, but the overflow dropped
			// the redirect event; only the native playlist knows they exist.
			queue.push(&mpvEvent{eventID: mpvEventIDQueueOverflow}, false)
			b.drainEvents()
			props["playlist"] = cString(`[{"id":12,"current":true,"playing":true},{"id":13}]`)
			props["eof-reached"] = cString("yes")
			props["pause"] = cString("yes")
			if native {
				playlist.num = 2
				playlist.values = &entries[1]
			}
			b.pollStats()
			if snap := b.Snapshot(); snap.State == "ended" {
				t.Fatalf("EOF on 12 ended playback while redirected sibling 13 was still queued")
			}

			// 12 finished; 13 now plays and is the terminal entry.
			props["playlist"] = cString(`[{"id":13,"current":true,"playing":true}]`)
			values[2][1].u = 1
			if native {
				playlist.num = 1
				playlist.values = &entries[2]
			}
			for range 3 {
				b.pollStats()
			}
			runtime.KeepAlive(lists) // The node unions store these pointers as integers.
			if snap := b.Snapshot(); snap.State != "ended" || snap.Error != "" {
				t.Fatalf("EOF on the final redirected sibling: %s (error %q), tracked entries %v, want ended", snap.State, snap.Error, b.activePlaylistEntries)
			}
		})
	}
}

// Codex re-review #14: if queue overflow drops a redirect (11 -> 12, 13) and
// startup times out before 12 starts, START_FILE(12) + FILE_LOADED must
// reconcile 12 against the native playlist and clear the timeout failure while
// still rejecting stale START_FILE events from earlier loads.
func TestPlaylistQueueOverflowStartFileClearsStartupTimeout(t *testing.T) {
	props := map[string][]byte{
		"playlist":             cString(`[{"id":11,"current":true,"playing":true}]`),
		"playlist-playing-pos": cString("0"),
		"idle-active":          cString("no"),
		"core-idle":            cString("yes"),
	}
	b, queue := wave3LaneIBackend(props, 11)
	wave6Open(t, b)

	// Overflow drops the 11 -> 12, 13 redirect event; startup then times out.
	queue.push(&mpvEvent{eventID: mpvEventIDQueueOverflow}, false)
	b.drainEvents()
	props["playlist"] = cString(`[{"id":12,"current":true,"playing":true},{"id":13}]`)
	b.mu.Lock()
	b.lastError = loadFailureMessage
	b.mu.Unlock()
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "failed" {
		t.Fatalf("snapshot after timeout: %s, want failed", snap.State)
	}

	// A stale START_FILE(9) not in the native playlist must NOT clear lastError.
	staleID := int64(9)
	queue.push(&mpvEvent{eventID: mpvEventIDStartFile, data: unsafe.Pointer(&staleID)}, false)
	queue.push(&mpvEvent{eventID: mpvEventIDFileLoaded}, false)
	b.drainEvents()
	if snap := b.Snapshot(); snap.State != "failed" {
		t.Fatalf("stale START_FILE(9) cleared timeout failure: %+v", snap)
	}

	// Now deliver START_FILE(12) and FILE_LOADED for the redirected entry.
	props["core-idle"] = cString("no")
	props["audio-codec-name"] = cString("aac")
	newID := int64(12)
	queue.push(&mpvEvent{eventID: mpvEventIDStartFile, data: unsafe.Pointer(&newID)}, false)
	queue.push(&mpvEvent{eventID: mpvEventIDFileLoaded}, false)
	b.drainEvents()
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "playing" || snap.Error != "" {
		t.Fatalf("after redirected START_FILE(12) + FILE_LOADED: state=%s err=%q, want playing", snap.State, snap.Error)
	}
}
