//go:build linux || windows

package mpvbackend

import (
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"binggantv/internal/player"
)

func TestLegacyLoadfileTracksPlaylistEntryEvents(t *testing.T) {
	for _, reason := range []struct {
		name string
		code int32
	}{
		{"EOF", mpvEndFileReasonEOF},
		{"error", mpvEndFileReasonError},
		{"redirect", mpvEndFileReasonRedirect},
	} {
		t.Run(reason.name, func(t *testing.T) {
			props := map[string][]byte{"playlist/0/id": cString("10")}
			b, queue := wave3LaneIBackend(props, 0)
			req := player.BackendOpenRequest{URL: "https://example.test/video.m3u8"}
			start := func(id int64) {
				queue.push(&mpvEvent{eventID: mpvEventIDStartFile, data: unsafe.Pointer(&id)}, false)
			}
			loaded := func() { queue.push(&mpvEvent{eventID: mpvEventIDFileLoaded}, false) }
			if err := b.Open(req); err != nil {
				t.Fatal(err)
			}
			start(10)
			loaded()
			b.drainEvents()
			if !b.ownsPlaylistEntry(10) {
				t.Fatal("initial legacy playlist entry was not tracked")
			}
			props["playlist/0/id"] = cString("11")
			if err := b.Open(req); err != nil {
				t.Fatal(err)
			}
			start(10)
			loaded()
			queue.endFile(10, mpvEndFileReasonEOF, 0, false)
			wave3LaneIPushEndFile(queue, mpvEventEndFile{reason: mpvEndFileReasonRedirect, playlistEntryID: 10})
			b.drainEvents()
			if !b.ownsPlaylistEntry(11) || b.endedEOF || b.sawBusy || b.lastError != "" {
				t.Fatal("stale events affected the new legacy load")
			}

			start(11)
			b.drainEvents()
			if !b.awaitingCurrentFileLoaded {
				t.Fatal("current legacy START_FILE was not matched")
			}
			b.lastError = "transient startup error"
			queue.endFile(10, mpvEndFileReasonError, -13, false)
			loaded()
			b.drainEvents()
			if b.lastError != "" || b.awaitingCurrentFileLoaded {
				t.Fatalf("current FILE_LOADED was lost: error=%q", b.lastError)
			}

			wave3LaneIPushEndFile(queue, mpvEventEndFile{
				reason: reason.code, playlistEntryID: 11, err: -13,
				playlistInsertID: 12, playlistInsertNumItems: 2,
			})
			b.drainEvents()
			switch reason.code {
			case mpvEndFileReasonEOF:
				if !b.endedEOF {
					t.Fatal("legacy EOF was lost")
				}
			case mpvEndFileReasonError:
				if b.lastError == "" {
					t.Fatal("legacy playback error was lost")
				}
			case mpvEndFileReasonRedirect:
				if got := b.activePlaylistEntries; !slices.Equal(got, []playlistEntryRange{{first: 12, count: 2}}) {
					t.Fatalf("legacy redirect ranges = %v", got)
				}
				start(12)
				loaded()
				queue.endFile(12, mpvEndFileReasonEOF, 0, false)
				b.drainEvents()
				if b.endedEOF || b.ownsPlaylistEntry(12) || !b.ownsPlaylistEntry(13) {
					t.Fatalf("first redirected EOF: ended=%t, active entries=%v", b.endedEOF, b.activePlaylistEntries)
				}
				queue.endFile(13, mpvEndFileReasonEOF, 0, false)
				b.drainEvents()
				if !b.endedEOF || len(b.activePlaylistEntries) != 0 {
					t.Fatalf("final redirected EOF: ended=%t, active entries=%v", b.endedEOF, b.activePlaylistEntries)
				}
			}
		})
	}
}

func TestLegacyRapidReopenRejectsUnownedTerminalEvents(t *testing.T) {
	for _, tc := range []struct {
		name          string
		replacementID string
	}{
		{"playlist property available", "11"},
		{"playlist property unavailable", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			props := map[string][]byte{"idle-active": cString("yes")}
			b, queue := wave3LaneIBackend(props, 0)
			b.loadFileWithEntryID = nil
			req := player.BackendOpenRequest{URL: "https://example.test/video.m3u8", TimeoutSec: 60}
			start := func(id int64) {
				queue.push(&mpvEvent{eventID: mpvEventIDStartFile, data: unsafe.Pointer(&id)}, false)
			}
			if err := b.Open(req); err != nil {
				t.Fatal(err)
			}
			b.lib.command = func(_ uintptr, args **byte) int32 {
				if goStringFromC(unsafe.Pointer(*args)) == "loadfile" {
					// Replace updates the playlist before the command returns.
					if tc.replacementID != "" {
						props["playlist/0/id"] = cString(tc.replacementID)
					}
					start(10)
					queue.endFile(10, mpvEndFileReasonError, -13, false)
				}
				return 0
			}
			if err := b.Open(req); err != nil {
				t.Fatal(err)
			}
			// Poll the delayed events from entry 10 before entry 11 starts.
			b.drainEvents()
			b.pollStats()
			if snap := b.Snapshot(); snap.State != "loading" || snap.Error != "" {
				t.Fatalf("old entry error reached replacement snapshot: %+v", snap)
			}
			queue.endFile(10, mpvEndFileReasonEOF, 0, false)
			b.drainEvents()
			if b.endedEOF {
				t.Fatal("old entry EOF reached replacement")
			}
			start(11)
			queue.endFile(11, mpvEndFileReasonError, -13, false)
			b.drainEvents()
			b.pollStats()
			wantError := tc.replacementID != ""
			if snap := b.Snapshot(); (snap.Error != "") != wantError || (snap.State == "failed") != wantError {
				t.Fatalf("replacement snapshot = %+v, want native failure=%t", snap, wantError)
			}
		})
	}
}

func TestLegacyLoadfileTracksAlreadyExpandedPlaylist(t *testing.T) {
	for _, errorID := range []int64{12, 15} {
		t.Run(strconv.FormatInt(errorID, 10), func(t *testing.T) {
			props := map[string][]byte{"idle-active": cString("yes")}
			b, queue := wave3LaneIBackend(props, 0)
			b.loadFileWithEntryID = nil
			b.lib.command = func(_ uintptr, args **byte) int32 {
				if goStringFromC(unsafe.Pointer(*args)) == "loadfile" {
					// The playlist has expanded before the property read, and
					// its original redirect entry is already gone.
					props["playlist"] = cString(`[{"id":11},{"id":12},{"id":15}]`)
					props["playlist/0/id"] = cString("11")
					wave3LaneIPushEndFile(queue, mpvEventEndFile{
						reason: mpvEndFileReasonRedirect, playlistEntryID: 10,
						playlistInsertID: 11, playlistInsertNumItems: 3,
					})
					queue.endFile(errorID, mpvEndFileReasonError, -13, false)
				}
				return 0
			}
			wave6Open(t, b)
			b.drainEvents()
			b.pollStats()
			if snap := b.Snapshot(); snap.State != "loading" || snap.Error != "" {
				t.Fatalf("snapshot after one entry %d failed = %+v, want loading", errorID, snap)
			}
			want := []playlistEntryRange{{first: 11, count: 2}, {first: 15, count: 1}}
			if errorID == 12 {
				want[0].count = 1
			} else {
				want = want[:1]
			}
			if got := b.activePlaylistEntries; !slices.Equal(got, want) {
				t.Fatalf("expanded playlist ranges = %v, want %v", got, want)
			}
			if got := b.maxPlaylistEntryID; got != 15 {
				t.Fatalf("maximum playlist entry ID = %d, want 15", got)
			}
		})
	}
}

func TestLegacyLoadfileReadsPlaylistNodeLargerThanCStringLimit(t *testing.T) {
	filename := cString("https://example.test/" + strings.Repeat("stream", 20))
	count := maxCString/(len(filename)-1) + 1
	const firstID = 1 << 54
	idKey, filenameKey := cString("id"), cString("filename")
	keys := [...]*byte{&idKey[0], &filenameKey[0]}
	values := make([][2]mpvNode, count)
	lists := make([]mpvNodeList, count)
	entries := make([]mpvNode, count)
	for i := range entries {
		values[i] = [2]mpvNode{{format: mpvFormatInt64, u: firstID + uint64(i)}, {format: mpvFormatString}}
		*(**byte)(unsafe.Pointer(&values[i][1].u)) = &filename[0]
		lists[i] = mpvNodeList{num: 2, values: &values[i][0], keys: &keys[0]}
		entries[i].format = mpvFormatNodeMap
		*(**mpvNodeList)(unsafe.Pointer(&entries[i].u)) = &lists[i]
	}
	playlist := mpvNodeList{num: int32(count), values: &entries[0]}
	b, queue := wave3LaneIBackend(nil, 0)
	readCalls, freeCalls := 0, 0
	b.lib.getProperty = func(_ uintptr, name *byte, format int32, result *mpvNode) int32 {
		readCalls++
		if got := goStringFromC(unsafe.Pointer(name)); got != "playlist" || format != mpvFormatNode {
			t.Fatalf("get_property(%q, %d), want playlist as node", got, format)
		}
		result.format = mpvFormatNodeArray
		*(**mpvNodeList)(unsafe.Pointer(&result.u)) = &playlist
		return 0
	}
	b.lib.freeNodeContents = func(result *mpvNode) {
		freeCalls++
		if result.format != mpvFormatNodeArray {
			t.Fatalf("free_node_contents received format %d, want array", result.format)
		}
	}
	b.lib.getPropertyString = func(_ uintptr, name *byte) unsafe.Pointer {
		t.Errorf("unexpected string property read of %q", goStringFromC(unsafe.Pointer(name)))
		return nil
	}
	wave6Open(t, b)
	runtime.KeepAlive(lists) // the node union stores these addresses as integers
	runtime.KeepAlive(filename)
	if readCalls != 1 || freeCalls != 1 {
		t.Fatalf("playlist node reads=%d frees=%d, want one of each", readCalls, freeCalls)
	}
	if want := []playlistEntryRange{{first: firstID, count: int64(count)}}; !slices.Equal(b.activePlaylistEntries, want) {
		t.Fatalf("playlist ranges = %v, want %v", b.activePlaylistEntries, want)
	}
	lastID := firstID + int64(count) - 1
	queue.endFile(lastID, mpvEndFileReasonEOF, 0, false)
	b.drainEvents()
	if want := []playlistEntryRange{{first: firstID, count: int64(count - 1)}}; b.endedEOF || !slices.Equal(b.activePlaylistEntries, want) {
		t.Fatalf("EOF for the highest entry ID: ended=%t, active entries=%v, want %v", b.endedEOF, b.activePlaylistEntries, want)
	}
}

func TestPlaylistFinalErrorAfterSiblingEOF(t *testing.T) {
	props := map[string][]byte{
		"playlist":             cString(`[{"id":11},{"id":12}]`),
		"playlist-playing-pos": cString("0"),
		"audio-codec-name":     cString("aac"),
	}
	b, queue := wave3LaneIBackend(props, 0)
	const nativeError = "failed to open second entry"
	message := cString(nativeError)
	b.lib.errorString = func(code int32) unsafe.Pointer {
		if code != -14 {
			t.Fatalf("native error code = %d, want -14", code)
		}
		return unsafe.Pointer(&message[0])
	}
	wave6Open(t, b)
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "playing" {
		t.Fatalf("snapshot before first entry ended = %+v, want playing", snap)
	}
	props["eof-reached"] = cString("yes")
	b.pollStats()
	beforeEvent := b.Snapshot()
	queue.endFile(11, mpvEndFileReasonEOF, 0, false)
	b.drainEvents()
	wasTerminal := b.endedEOF
	remaining := slices.Clone(b.activePlaylistEntries)
	b.pollStats()
	beforeSibling := b.Snapshot()
	props["idle-active"] = cString("yes")
	b.pollStats()
	between := b.Snapshot()
	queue.endFile(12, mpvEndFileReasonError, -14, false)
	b.drainEvents()
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "failed" || snap.Error != nativeError || len(b.activePlaylistEntries) != 0 {
		t.Errorf("snapshot after final error = %+v, active entries = %v", snap, b.activePlaylistEntries)
	}
	if wasTerminal || !slices.Equal(remaining, []playlistEntryRange{{first: 12, count: 1}}) || between.State != "loading" || between.Error != "" {
		t.Errorf("after first EOF: terminal=%t, active entries=%v, snapshot=%+v", wasTerminal, remaining, between)
	}
	if beforeEvent.State == "ended" || beforeSibling.State == "ended" {
		t.Errorf("first entry's EOF ended the playlist: before END_FILE=%+v, before sibling starts=%+v", beforeEvent, beforeSibling)
	}
}

func TestPlaylistFinalKeepOpenEOF(t *testing.T) {
	props := map[string][]byte{
		"playlist":             cString(`[{"id":11},{"id":12}]`),
		"playlist-playing-pos": cString("0"),
		"audio-codec-name":     cString("aac"),
	}
	b, queue := wave3LaneIBackend(props, 0)
	wave6Open(t, b)
	b.pollStats()
	queue.endFile(11, mpvEndFileReasonEOF, 0, false)
	id := int64(12)
	queue.push(&mpvEvent{eventID: mpvEventIDStartFile, data: unsafe.Pointer(&id)}, false)
	queue.push(&mpvEvent{eventID: mpvEventIDFileLoaded}, false)
	b.drainEvents()
	props["playlist-playing-pos"] = cString("1")
	props["eof-reached"] = cString("yes")
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "ended" || snap.Error != "" {
		t.Fatalf("final keep-open EOF without END_FILE = %+v, want ended", snap)
	}
}

func TestPlaylistSiblingFailureWaitsForSurvivor(t *testing.T) {
	for _, outcome := range []string{"loads", "fails", "redirects to empty playlist"} {
		t.Run(outcome, func(t *testing.T) {
			props := map[string][]byte{
				"playlist":             cString(`[{"id":11},{"id":12}]`),
				"playlist-playing-pos": cString("0"),
				"core-idle":            cString("yes"),
			}
			b, queue := wave3LaneIBackend(props, 0)
			wave6Open(t, b)
			start := func(id int64) {
				queue.push(&mpvEvent{eventID: mpvEventIDStartFile, data: unsafe.Pointer(&id)}, false)
			}
			start(11)
			b.drainEvents()
			b.pollStats()
			if !b.sawBusy {
				t.Fatal("first entry never reached the load path")
			}

			queue.endFile(11, mpvEndFileReasonError, -13, false)
			props["idle-active"] = cString("yes")
			b.drainEvents()
			b.pollStats()
			if snap := b.Snapshot(); snap.State != "loading" || snap.Error != "" {
				t.Fatalf("snapshot between entries = %+v, want loading", snap)
			}
			if b.ownsPlaylistEntry(11) || !b.ownsPlaylistEntry(12) {
				t.Fatalf("playlist after error = %v, want only surviving entry", b.activePlaylistEntries)
			}

			start(12)
			props["idle-active"] = cString("no")
			b.drainEvents()
			b.pollStats()
			if snap := b.Snapshot(); snap.State != "loading" || snap.Error != "" {
				t.Fatalf("snapshot while second entry opens = %+v, want loading", snap)
			}
			switch outcome {
			case "loads":
				props["core-idle"] = cString("no")
				props["audio-codec-name"] = cString("aac")
				queue.push(&mpvEvent{eventID: mpvEventIDFileLoaded}, false)
				b.drainEvents()
				b.pollStats()
				if snap := b.Snapshot(); snap.State != "playing" || snap.Error != "" || b.pendingSiblingError != "" {
					t.Fatalf("snapshot after surviving entry loaded = %+v, pending error = %q", snap, b.pendingSiblingError)
				}
			case "fails":
				queue.endFile(12, mpvEndFileReasonError, -14, false)
				b.drainEvents()
				b.pollStats()
				if snap := b.Snapshot(); snap.State != "failed" || snap.Error != "mpv playback error (-14)" || len(b.activePlaylistEntries) != 0 {
					t.Fatalf("snapshot after both failed = %+v, playlist = %v", snap, b.activePlaylistEntries)
				}
			case "redirects to empty playlist":
				queue.endFile(12, mpvEndFileReasonRedirect, 0, false)
				b.drainEvents()
				b.pollStats()
				if snap := b.Snapshot(); snap.State != "failed" || snap.Error != "mpv playback error (-13)" || len(b.activePlaylistEntries) != 0 {
					t.Fatalf("snapshot after failed sibling and empty redirect = %+v, playlist = %v", snap, b.activePlaylistEntries)
				}
			}
		})
	}
}

func TestMPVMetadataPollDuringOpenAndStop(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event mpvEvent
	}{
		{"property change", mpvEvent{eventID: mpvEventIDPropertyChange, replyUserdata: staticMetadata}},
		{"file loaded", mpvEvent{eventID: mpvEventIDFileLoaded}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			props := map[string][]byte{
				"playlist-playing-pos": cString("0"),
				"width":                cString("1920"),
				"height":               cString("1080"),
			}
			b, queue := wave3LaneIBackend(props, 42)
			wave6Open(t, b)
			b.pollStats()
			if got := b.Snapshot().Width; got != 1920 {
				t.Fatalf("initial metadata width = %d, want 1920", got)
			}

			readingWidth, allowRead, pollDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
			getProperty := b.lib.getPropertyString
			b.lib.getPropertyString = func(handle uintptr, name *byte) unsafe.Pointer {
				if goStringFromC(unsafe.Pointer(name)) == "width" {
					close(readingWidth)
					<-allowRead
				}
				return getProperty(handle, name)
			}
			queue.push(&tc.event, false)
			go func() {
				defer close(pollDone)
				b.drainEvents()
				b.pollStats()
			}()
			func() {
				defer close(allowRead)
				select {
				case <-readingWidth:
				case <-pollDone:
					t.Fatal("event did not invalidate cached dimensions")
				}
				// The event-triggered poll still has the old load's metadata.
				b.Stop()
				wave6Open(t, b)
			}()
			<-pollDone
			if got := b.Snapshot().Width; got != 0 {
				t.Fatalf("stale poll published width %d into replacement load", got)
			}

			b.lib.getPropertyString = getProperty
			props["width"], props["height"] = cString("1280"), cString("720")
			b.pollStats()
			if got := b.Snapshot().Width; got != 1280 {
				t.Fatalf("metadata without a property event after reopen = %d, want 1280", got)
			}
		})
	}
}

func TestPausedMPVRenderOnDimensionsAndTileResize(t *testing.T) {
	props := map[string][]byte{"playlist-playing-pos": cString("0"), "pause": cString("yes")}
	b, _ := wave3LaneIBackend(props, 1)
	b.renderWake = make(chan struct{}, 1)
	b.stopCh = make(chan struct{})
	b.renderDoneCh = make(chan struct{})
	b.lib.renderContextCreate = func(ctx *uintptr, _ uintptr, _ unsafe.Pointer) int32 { *ctx = 1; return 0 }
	b.lib.renderContextFree = func(uintptr) {}
	b.lib.renderSetUpdateCallback = func(_, _, _ uintptr) {}
	b.lib.renderContextUpdate = func(uintptr) uint64 { return 0 }
	renders := make(chan [2]int32, 3)
	b.lib.renderContextRender = func(_ uintptr, params unsafe.Pointer) int32 {
		renders <- *(*[2]int32)((*mpvRenderParam)(params).data)
		return 0
	}
	ready := make(chan error, 1)
	go b.renderLoop(ready)
	defer func() {
		close(b.stopCh)
		<-b.renderDoneCh
	}()
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	open := func() {
		t.Helper()
		if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/video.mp4", AspectMode: 2, DisplayWidth: 640, DisplayHeight: 480}); err != nil {
			t.Fatal(err)
		}
	}
	wantRender := func(w, h int32) {
		t.Helper()
		select {
		case got := <-renders:
			if got != [2]int32{w, h} {
				t.Fatalf("render target = %v, want %d×%d", got, w, h)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("paused render did not run")
		}
	}
	open()
	b.pollStats()
	signalMPV(b.renderWake)
	props["width"], props["height"] = cString("1920"), cString("1080")
	b.metadata.dirty = allMetadata
	b.pollStats()
	if got := b.Snapshot().State; got != "paused" {
		t.Fatalf("state = %s, want paused", got)
	}
	wantRender(640, 480)

	b.SetDisplaySize(800, 800)
	wantRender(800, 800)

	open()
	b.pollStats()
	wantRender(640, 480)
}
