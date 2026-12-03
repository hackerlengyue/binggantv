//go:build linux || windows

package mpvbackend

import (
	"encoding/json"
	"runtime"
	"sync"
	"testing"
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

func TestAwaitingPlaylistSiblingClearsOnActivePlayback(t *testing.T) {
	props := map[string][]byte{
		"playlist":             cString(`[{"id":11},{"id":12,"current":true,"playing":true}]`),
		"playlist-playing-pos": cString("1"),
		"idle-active":          cString("no"),
		"core-idle":            cString("no"),
		"width":                cString("1280"),
		"height":               cString("720"),
	}
	b, queue := wave3LaneIBackend(props, 10)
	wave6Open(t, b)

	// Redirect 10 -> [11, 12], then fail 11 so awaitingPlaylistSibling is set.
	redirect := mpvEventEndFile{reason: mpvEndFileReasonRedirect, playlistEntryID: 10, playlistInsertID: 11, playlistInsertNumItems: 2}
	fail11 := mpvEventEndFile{reason: mpvEndFileReasonError, err: -13, playlistEntryID: 11}
	queue.push(&mpvEvent{eventID: mpvEventIDEndFile, data: unsafe.Pointer(&redirect)}, false)
	queue.push(&mpvEvent{eventID: mpvEventIDEndFile, data: unsafe.Pointer(&fail11)}, false)
	b.drainEvents()

	// Simulate FILE_LOADED dropped by queue overflow while sibling 12 actively plays.
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "playing" || snap.Error != "" {
		t.Fatalf("sibling 12 active playback = %+v, want playing", snap)
	}

	// Pausing past LoadTimeout must report "paused", not "loading" or "failed".
	props["pause"] = cString("yes")
	props["core-idle"] = cString("yes")
	b.mu.Lock()
	b.loadStarted = b.loadStarted.Add(-2 * loadTimeout)
	b.mu.Unlock()
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "paused" || snap.Error != "" {
		t.Fatalf("paused sibling after dropped FILE_LOADED = %+v, want paused", snap)
	}

	// Reaching keep-open EOF on the final sibling must report "ended".
	props["eof-reached"] = cString("yes")
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "ended" || snap.Error != "" {
		t.Fatalf("keep-open EOF on final sibling = %+v, want ended", snap)
	}
}

func TestRetirePlaylistEntryBoundsSplitsAndIgnoresMissing(t *testing.T) {
	b := &Backend{
		activePlaylistEntries: []playlistEntryRange{{first: 1, count: 2000}},
		maxPlaylistEntryID:    2000,
	}
	// Missing ID must not panic.
	b.retirePlaylistEntry(9999)
	// Out-of-order retirements split ranges; tracking stays bounded.
	for id := int64(2); id < 2000; id += 2 {
		b.retirePlaylistEntry(id)
		if len(b.activePlaylistEntries) > maxActivePlaylistRanges {
			t.Fatalf("activePlaylistEntries grew to %d, limit %d", len(b.activePlaylistEntries), maxActivePlaylistRanges)
		}
	}
}

func TestMalformedMPVNodeListDoesNotPanic(t *testing.T) {
	nilKeysAndValues := mpvNodeList{num: 2}
	mapNode := mpvNode{format: mpvFormatNodeMap}
	*(**mpvNodeList)(unsafe.Pointer(&mapNode.u)) = &nilKeysAndValues
	if got := mapNode.mapField("id"); got.format != 0 {
		t.Fatalf("mapField on nil keys/values = %+v, want zero", got)
	}

	b := &Backend{
		handle: 1,
		lib: &mpvLib{
			getProperty: func(_ uintptr, _ *byte, _ int32, result *mpvNode) int32 {
				result.format = mpvFormatNodeArray
				*(**mpvNodeList)(unsafe.Pointer(&result.u)) = &nilKeysAndValues
				return 0
			},
			freeNodeContents: func(*mpvNode) {},
		},
	}
	called := 0
	if ok := b.visitPlaylistNode(func(playlistEntry) { called++ }); !ok || called != 0 {
		t.Fatalf("visitPlaylistNode(nil values) = ok:%v called:%d, want true, 0", ok, called)
	}
	runtime.KeepAlive(nilKeysAndValues)
}

func TestDrainEventsStopsOnceClosed(t *testing.T) {
	calls := 0
	b := &Backend{
		handle: 1,
		closed: true,
		lib: &mpvLib{
			waitEvent: func(uintptr, float64) unsafe.Pointer {
				calls++
				return nil
			},
		},
	}
	if more := b.drainEvents(); more || calls != 0 {
		t.Fatalf("drainEvents on closed backend: more=%v calls=%d, want false, 0", more, calls)
	}
}

func TestSeekRevivalMergesAndSkipsZeroEntryID(t *testing.T) {
	b := &Backend{
		handle: 1,
		lib: &mpvLib{
			command: func(uintptr, **byte) int32 { return 0 },
		},
		endedEOF:             true,
		endedPlaylistEntryID: 0,
	}
	b.Seek(5)
	if len(b.activePlaylistEntries) != 0 {
		t.Fatalf("Seek revived invalid zero entry ID: %+v", b.activePlaylistEntries)
	}

	b.endedEOF = true
	b.endedPlaylistEntryID = 10
	b.activePlaylistEntries = []playlistEntryRange{{first: 11, count: 1}}
	b.maxPlaylistEntryID = 11
	b.Seek(5)
	if len(b.activePlaylistEntries) != 1 || b.activePlaylistEntries[0] != (playlistEntryRange{first: 10, count: 2}) {
		t.Fatalf("Seek revival did not merge ranges: %+v", b.activePlaylistEntries)
	}
}

func TestAwaitingPlaylistSiblingRejectsOutgoingEOF(t *testing.T) {
	props := map[string][]byte{
		"playlist":             cString(`[{"id":11,"playing":true},{"id":12}]`),
		"playlist-playing-pos": cString("0"),
		"width":                cString("1280"),
		"eof-reached":          cString("yes"),
	}
	b, queue := wave3LaneIBackend(props, 0)
	wave6Open(t, b)
	end := mpvEventEndFile{reason: mpvEndFileReasonError, err: -13, playlistEntryID: 11}
	queue.push(&mpvEvent{eventID: mpvEventIDEndFile, data: unsafe.Pointer(&end)}, false)
	queue.push(&mpvEvent{eventID: mpvEventIDQueueOverflow}, false)
	b.drainEvents()
	for _, coreIdle := range [][]byte{nil, cString("no")} {
		props["core-idle"] = coreIdle
		b.pollStats()
		if snap := b.Snapshot(); snap.State != "loading" || !b.awaitingPlaylistSibling || b.pendingSiblingError == "" {
			t.Errorf("outgoing entry with core-idle %q = %s, awaiting=%t, pending=%q",
				coreIdle, snap.State, b.awaitingPlaylistSibling, b.pendingSiblingError)
		}
	}
}

func TestPlaylistQueueOverflowRecoversSiblingThatStartsPaused(t *testing.T) {
	props := map[string][]byte{
		"playlist":             cString(`[{"id":11,"playing":true},{"id":12}]`),
		"playlist-playing-pos": cString("0"),
		"core-idle":            cString("yes"),
		"pause":                cString("yes"),
	}
	b, queue := wave3LaneIBackend(props, 0)
	wave6Open(t, b)
	end := mpvEventEndFile{reason: mpvEndFileReasonError, err: -13, playlistEntryID: 11}
	queue.push(&mpvEvent{eventID: mpvEventIDEndFile, data: unsafe.Pointer(&end)}, false)
	queue.push(&mpvEvent{eventID: mpvEventIDQueueOverflow}, false)
	b.drainEvents()

	props["playlist"] = cString(`[{"id":11},{"id":12,"playing":true}]`)
	props["playlist-playing-pos"] = cString("1")
	b.pollStats()
	if !b.awaitingPlaylistSibling || b.Snapshot().State != "loading" {
		t.Fatal("pause alone confirmed playback before metadata was available")
	}
	props["width"], props["height"] = cString("1280"), cString("720")
	b.metadata.dirty = allMetadata
	b.loadStarted = time.Now().Add(-2 * time.Minute)
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "paused" || snap.Error != "" || b.awaitingPlaylistSibling || b.pendingSiblingError != "" {
		t.Fatalf("loaded sibling after timeout = %+v, awaiting=%t, pending=%q", snap, b.awaitingPlaylistSibling, b.pendingSiblingError)
	}
}

func TestTruncatedPlaylistRangesRecoverLaterLowID(t *testing.T) {
	for _, reason := range []int32{mpvEndFileReasonEOF, mpvEndFileReasonError} {
		// Start with distinct ranges, with the lowest ID last in playback order.
		entries := make([]map[string]any, maxActivePlaylistRanges+1)
		for i := range entries {
			entries[i] = map[string]any{"id": 3 + 2*i}
		}
		entries[len(entries)-1]["id"] = 1
		entries[0]["playing"] = true
		playlist, err := json.Marshal(entries)
		if err != nil {
			t.Fatal(err)
		}
		props := map[string][]byte{
			"playlist": cString(string(playlist)), "playlist-playing-pos": cString("0"),
			"core-idle": cString("no"), "width": cString("1280"), "height": cString("720"),
		}
		b, queue := wave3LaneIBackend(props, 0)
		wave6Open(t, b)
		if len(b.activePlaylistEntries) != maxActivePlaylistRanges || b.ownsPlaylistEntry(1) {
			t.Fatalf("fixture did not trim the last playlist entry: %v", b.activePlaylistEntries)
		}
		b.pollStats()
		for i := 0; i < len(entries)-1; i++ {
			end := mpvEventEndFile{reason: reason, err: -13, playlistEntryID: int64(3 + 2*i)}
			queue.push(&mpvEvent{eventID: mpvEventIDEndFile, data: unsafe.Pointer(&end)}, false)
		}
		b.drainEventsBounded(8)
		props["idle-active"] = cString("yes")
		b.pollStats()
		if snap := b.Snapshot(); snap.State != "loading" {
			t.Errorf("penultimate entry reason %d: %s, want loading", reason, snap.State)
		}
		props["idle-active"] = cString("no")
		props["playlist"] = cString(`[{"id":1,"playing":true}]`)
		b.pollStats()
		if snap := b.Snapshot(); snap.State != "playing" {
			t.Errorf("last sibling reason %d: %s, want playing", reason, snap.State)
		}
		end := mpvEventEndFile{reason: mpvEndFileReasonEOF, playlistEntryID: 1}
		queue.push(&mpvEvent{eventID: mpvEventIDEndFile, data: unsafe.Pointer(&end)}, false)
		b.drainEvents()
		props["idle-active"] = cString("yes")
		b.pollStats()
		if snap := b.Snapshot(); snap.State != "ended" || snap.Error != "" {
			t.Errorf("last sibling EOF after reason %d: %s (%q), want ended", reason, snap.State, snap.Error)
		}
	}
}

func TestTruncatedPlaylistRangesReconcileUntrackedEvents(t *testing.T) {
	props := map[string][]byte{"playlist": cString(`[{"id":1,"playing":true}]`)}
	b, queue := wave3LaneIBackend(props, 20)
	wave6Open(t, b)
	for i := range maxActivePlaylistRanges {
		b.activePlaylistEntries = append(b.activePlaylistEntries, playlistEntryRange{first: int64(21 + i*2), count: 1})
	}
	b.trimPlaylistEntryRangesLocked()
	b.lastError = loadFailureMessage
	for _, id := range []int64{19, 1} {
		queue.push(&mpvEvent{eventID: mpvEventIDStartFile, data: unsafe.Pointer(&id)}, false)
		queue.push(&mpvEvent{eventID: mpvEventIDFileLoaded}, false)
		b.drainEvents()
		if id == 19 && b.lastError != loadFailureMessage {
			t.Fatal("stale START_FILE cleared the load failure")
		}
	}
	if b.lastError != "" {
		t.Fatalf("owned, untracked START_FILE did not clear failure: %q", b.lastError)
	}
}
