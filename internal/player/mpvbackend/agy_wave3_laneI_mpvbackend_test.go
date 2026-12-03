//go:build linux || windows

package mpvbackend

import (
	"slices"
	"sync"
	"testing"
	"time"
	"unsafe"

	"binggantv/internal/player"
)

// wave3LaneIBackend builds a bare backend whose events and properties are
// driven synchronously by the tests, mirroring the wave6 event harness.
func wave3LaneIBackend(props map[string][]byte, entryID int64) (*Backend, *fakeMPVEventQueue) {
	q := &fakeMPVEventQueue{}
	b := &Backend{handle: 1, lib: wave6TestLib(q, props)}
	b.loadFileWithEntryID = func(uintptr, string) (int64, int32) { return entryID, 0 }
	return b, q
}

func wave3LaneIPushEndFile(q *fakeMPVEventQueue, end mpvEventEndFile) {
	q.push(&mpvEvent{eventID: mpvEventIDEndFile, data: unsafe.Pointer(&end)}, false)
}

// An empty playlist redirect retires the only owned entry and libmpv goes
// idle before the stats poll can confirm playback. The failure must surface
// immediately instead of sitting in "loading" until the 60 s load timeout.
func TestEmptyPlaylistRedirectFailsBeforeLoadTimeout(t *testing.T) {
	props := map[string][]byte{
		"idle-active":          cString("yes"),
		"playlist-playing-pos": cString("-1"),
	}
	b, q := wave3LaneIBackend(props, 42)
	if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/stream", TimeoutSec: 60}); err != nil {
		t.Fatal(err)
	}

	wave3LaneIPushEndFile(q, mpvEventEndFile{
		reason:                 mpvEndFileReasonRedirect,
		playlistEntryID:        42,
		playlistInsertID:       0,
		playlistInsertNumItems: 0,
	})
	b.drainEvents()
	if got := b.activePlaylistEntries; len(got) != 0 {
		t.Fatalf("active playlist entries after empty redirect = %v, want none", got)
	}

	b.pollStats()
	if snap := b.Snapshot(); snap.State != "failed" || snap.Error != loadFailureMessage {
		t.Fatalf("snapshot after empty redirect = %+v, want immediate %q failure", snap, loadFailureMessage)
	}
}

// An empty redirect can fail a legacy load immediately when its entry ID was
// found in the playlist. A redirect with no verified ID leaves stats polling
// in charge of playback state.
func TestLegacyEmptyPlaylistRedirectOwnership(t *testing.T) {
	t.Run("owned redirect fails immediately", func(t *testing.T) {
		props := map[string][]byte{
			"playlist/0/id":        cString("1"),
			"idle-active":          cString("yes"),
			"playlist-playing-pos": cString("-1"),
		}
		b, q := wave3LaneIBackend(props, 0)
		if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/empty.m3u", TimeoutSec: 60}); err != nil {
			t.Fatal(err)
		}
		wave3LaneIPushEndFile(q, mpvEventEndFile{
			reason:                 mpvEndFileReasonRedirect,
			playlistEntryID:        1,
			playlistInsertID:       0,
			playlistInsertNumItems: 0,
		})
		b.drainEvents()
		b.pollStats()
		if snap := b.Snapshot(); snap.State != "failed" || snap.Error != loadFailureMessage {
			t.Fatalf("owned empty redirect snapshot = %+v, want immediate %q failure", snap, loadFailureMessage)
		}
	})

	t.Run("unverified redirect stays loading", func(t *testing.T) {
		props := map[string][]byte{
			"idle-active":          cString("yes"),
			"playlist-playing-pos": cString("-1"),
		}
		b, q := wave3LaneIBackend(props, 0)
		if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/list.m3u", TimeoutSec: 60}); err != nil {
			t.Fatal(err)
		}
		wave3LaneIPushEndFile(q, mpvEventEndFile{
			reason:                 mpvEndFileReasonRedirect,
			playlistEntryID:        1,
			playlistInsertID:       0,
			playlistInsertNumItems: 0,
		})
		b.drainEvents()
		b.pollStats()
		if snap := b.Snapshot(); snap.State != "loading" || snap.Error != "" {
			t.Fatalf("unverified empty redirect snapshot = %+v, want loading without error", snap)
		}
	})

	t.Run("post-stop empty redirect ignored", func(t *testing.T) {
		props := map[string][]byte{
			"playlist/0/id":        cString("1"),
			"idle-active":          cString("yes"),
			"playlist-playing-pos": cString("-1"),
		}
		b, q := wave3LaneIBackend(props, 0)
		if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/empty.m3u", TimeoutSec: 60}); err != nil {
			t.Fatal(err)
		}
		b.Stop()
		wave3LaneIPushEndFile(q, mpvEventEndFile{
			reason:                 mpvEndFileReasonRedirect,
			playlistEntryID:        1,
			playlistInsertID:       0,
			playlistInsertNumItems: 0,
		})
		b.drainEvents()
		b.pollStats()
		if snap := b.Snapshot(); snap.State != "idle" || snap.Error != "" {
			t.Fatalf("post-stop empty redirect snapshot = %+v, want idle without error", snap)
		}
	})
}

// A redirect from a previous Open carries an entry ID this load never tracked.
// With no tracked entries at all it must not be mistaken for an empty playlist
// redirect, and with siblings present it must leave the playlist untouched.
func TestStaleRedirectDoesNotFailCurrentLoad(t *testing.T) {
	props := map[string][]byte{
		"idle-active":          cString("yes"),
		"playlist-playing-pos": cString("-1"),
	}
	stale := func(id int64) mpvEventEndFile {
		return mpvEventEndFile{
			reason:                 mpvEndFileReasonRedirect,
			playlistEntryID:        id,
			playlistInsertID:       id + 1,
			playlistInsertNumItems: 1,
		}
	}

	t.Run("empty playlist", func(t *testing.T) {
		b, q := wave3LaneIBackend(props, 0)
		if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/stream", TimeoutSec: 60}); err != nil {
			t.Fatal(err)
		}
		wave3LaneIPushEndFile(q, stale(41))
		b.drainEvents()
		if b.lastError != "" {
			t.Fatalf("stale redirect set lastError = %q", b.lastError)
		}
		b.pollStats()
		if snap := b.Snapshot(); snap.State != "loading" || snap.Error != "" {
			t.Fatalf("stale redirect snapshot = %+v, want loading without error", snap)
		}
	})

	t.Run("owned sibling retained", func(t *testing.T) {
		b, q := wave3LaneIBackend(props, 42)
		if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/stream", TimeoutSec: 60}); err != nil {
			t.Fatal(err)
		}
		wave3LaneIPushEndFile(q, stale(41))
		b.drainEvents()
		if b.lastError != "" {
			t.Fatalf("stale redirect set lastError = %q", b.lastError)
		}
		if got, want := b.activePlaylistEntries, []playlistEntryRange{{first: 42, count: 1}}; !slices.Equal(got, want) {
			t.Fatalf("active playlist entries after stale redirect = %v, want %v", got, want)
		}
	})
}

// A redirect that inserts nothing but leaves a sibling in the playlist is not
// a failed load: the surviving entry may still start.
func TestEmptyRedirectWithSurvivingSiblingsDoesNotFailLoad(t *testing.T) {
	props := map[string][]byte{
		"idle-active":          cString("no"),
		"core-idle":            cString("yes"),
		"playlist-playing-pos": cString("0"),
	}
	b, q := wave3LaneIBackend(props, 10)
	if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/stream", TimeoutSec: 60}); err != nil {
		t.Fatal(err)
	}
	// The sibling arrived through an earlier redirect of the same load.
	b.activePlaylistEntries = append(b.activePlaylistEntries, playlistEntryRange{first: 11, count: 2})
	b.mergePlaylistEntryRangesLocked()
	b.pollStats()
	if !b.sawBusy || b.Snapshot().State != "loading" {
		t.Fatalf("first entry did not reach loading: sawBusy=%t, snapshot=%+v", b.sawBusy, b.Snapshot())
	}
	previousStart := time.Now().Add(-2 * time.Minute)
	b.loadStarted = previousStart
	props["idle-active"] = cString("yes")
	props["playlist-playing-pos"] = cString("-1")

	wave3LaneIPushEndFile(q, mpvEventEndFile{
		reason:                 mpvEndFileReasonRedirect,
		playlistEntryID:        10,
		playlistInsertID:       0,
		playlistInsertNumItems: 0,
	})
	b.drainEvents()
	if b.lastError != "" {
		t.Fatalf("empty redirect with surviving siblings set lastError = %q", b.lastError)
	}
	if got, want := b.activePlaylistEntries, []playlistEntryRange{{first: 11, count: 2}}; !slices.Equal(got, want) {
		t.Fatalf("active playlist entries = %v, want %v", got, want)
	}
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "loading" || snap.Error != "" {
		t.Fatalf("surviving sibling snapshot = %+v, want loading without error", snap)
	}
	if !b.awaitingPlaylistSibling || !b.loadStarted.After(previousStart) {
		t.Fatalf("redirect did not restart the sibling startup timer: waiting=%t, start=%v", b.awaitingPlaylistSibling, b.loadStarted)
	}
}

// Regression test: an empty redirect queued after drainEvents and during the
// idle-active property read must never publish a spurious "failed" snapshot to
// subscribers when another owned playlist sibling survives.
func TestEmptyRedirectQueuedDuringIdleActiveReadDoesNotPublishFailure(t *testing.T) {
	for _, tc := range []struct {
		name        string
		loadElapsed time.Duration
	}{
		{name: "within load timeout", loadElapsed: time.Second},
		{name: "past load timeout", loadElapsed: 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			props := map[string][]byte{
				"idle-active":          cString("no"),
				"core-idle":            cString("yes"),
				"playlist-playing-pos": cString("0"),
			}
			b, q := wave3LaneIBackend(props, 10)
			b.listeners = make(map[uint64]func(player.BackendSnapshot))
			b.stopCh = make(chan struct{})
			b.notifyCh = make(chan struct{}, 1)
			notifyDone := make(chan struct{})
			go func() {
				defer close(notifyDone)
				b.notifyLoop()
			}()
			defer func() {
				close(b.stopCh)
				<-notifyDone
			}()

			var (
				subMu sync.Mutex
				subCh = make(chan player.BackendSnapshot, 16)
				seen  []player.BackendSnapshot
			)
			sub := b.OnUpdate(func(snap player.BackendSnapshot) {
				subMu.Lock()
				seen = append(seen, snap)
				subMu.Unlock()
				select {
				case subCh <- snap:
				default:
				}
			})
			defer func() { _ = sub.Close() }()

			if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/stream", TimeoutSec: 60}); err != nil {
				t.Fatal(err)
			}
			// Add a surviving owned sibling alongside entry 10.
			b.activePlaylistEntries = append(b.activePlaylistEntries, playlistEntryRange{first: 11, count: 1})
			b.mergePlaylistEntryRangesLocked()

			b.pollStats()
			if !b.sawBusy || b.Snapshot().State != "loading" {
				t.Fatalf("initial poll did not reach loading: sawBusy=%t snap=%+v", b.sawBusy, b.Snapshot())
			}

			// Drain events first so the queue is empty before pollStats begins.
			b.drainEvents()
			b.mu.Lock()
			b.loadStarted = time.Now().Add(-tc.loadElapsed)
			b.mu.Unlock()

			// Simulate libmpv transitioning to idle-active=yes and queuing an
			// empty redirect for entry 10 right during the idle-active read.
			baseGetProp := b.lib.getPropertyString
			redirectQueued := false
			b.lib.getPropertyString = func(handle uintptr, name *byte) unsafe.Pointer {
				if goStringFromC(unsafe.Pointer(name)) == "idle-active" {
					if !redirectQueued {
						redirectQueued = true
						props["idle-active"] = cString("yes")
						props["playlist-playing-pos"] = cString("-1")
						wave3LaneIPushEndFile(q, mpvEventEndFile{
							reason:                 mpvEndFileReasonRedirect,
							playlistEntryID:        10,
							playlistInsertID:       0,
							playlistInsertNumItems: 0,
						})
					}
				}
				return baseGetProp(handle, name)
			}

			b.pollStats()
			if snap := b.Snapshot(); snap.State != "loading" || snap.Error != "" {
				t.Fatalf("poll snapshot during empty redirect with surviving sibling = %+v, want loading without error", snap)
			}
			b.drainEvents()
			b.pollStats()
			if snap := b.Snapshot(); snap.State != "loading" || snap.Error != "" {
				t.Fatalf("post-drain snapshot with surviving sibling = %+v, want loading without error", snap)
			}
			if got, want := b.activePlaylistEntries, []playlistEntryRange{{first: 11, count: 1}}; !slices.Equal(got, want) {
				t.Fatalf("active playlist entries = %v, want %v", got, want)
			}

			// Wait for notifyLoop to observe the latest snapshot and verify
			// subscribers never received a spurious failure.
			select {
			case <-subCh:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for subscriber notification")
			}
			subMu.Lock()
			defer subMu.Unlock()
			for _, snap := range seen {
				if snap.State == "failed" || snap.Error != "" {
					t.Fatalf("subscriber received spurious failure snapshot: %+v (all=%+v)", snap, seen)
				}
			}
		})
	}
}

// Regression test: an empty redirect arriving during the SECOND idle-active
// read (after the initial failure-reconcile drain) must still be reconciled
// rather than committing a false timeout failure while an owned sibling remains.
func TestEmptyRedirectQueuedDuringSecondIdleActiveReadDoesNotPublishFailure(t *testing.T) {
	for _, tc := range []struct {
		name         string
		queueOnFirst bool
		loadElapsed  time.Duration
	}{
		{name: "empty first drain then redirect on second read", queueOnFirst: false, loadElapsed: 2 * time.Minute},
		{name: "property event on first read then redirect on second read", queueOnFirst: true, loadElapsed: 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			props := map[string][]byte{
				"idle-active":          cString("no"),
				"core-idle":            cString("yes"),
				"playlist-playing-pos": cString("0"),
			}
			b, q := wave3LaneIBackend(props, 10)
			b.listeners = make(map[uint64]func(player.BackendSnapshot))
			b.stopCh = make(chan struct{})
			b.notifyCh = make(chan struct{}, 1)
			notifyDone := make(chan struct{})
			go func() {
				defer close(notifyDone)
				b.notifyLoop()
			}()
			defer func() {
				close(b.stopCh)
				<-notifyDone
			}()

			var (
				subMu sync.Mutex
				subCh = make(chan player.BackendSnapshot, 16)
				seen  []player.BackendSnapshot
			)
			sub := b.OnUpdate(func(snap player.BackendSnapshot) {
				subMu.Lock()
				seen = append(seen, snap)
				subMu.Unlock()
				select {
				case subCh <- snap:
				default:
				}
			})
			defer func() { _ = sub.Close() }()

			if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/stream", TimeoutSec: 60}); err != nil {
				t.Fatal(err)
			}
			b.activePlaylistEntries = append(b.activePlaylistEntries, playlistEntryRange{first: 11, count: 1})
			b.mergePlaylistEntryRangesLocked()

			b.pollStats()
			if !b.sawBusy || b.Snapshot().State != "loading" {
				t.Fatalf("initial poll did not reach loading: sawBusy=%t snap=%+v", b.sawBusy, b.Snapshot())
			}

			b.drainEvents()
			b.mu.Lock()
			b.loadStarted = time.Now().Add(-tc.loadElapsed)
			b.mu.Unlock()
			props["idle-active"] = cString("yes")
			props["playlist-playing-pos"] = cString("-1")

			baseGetProp := b.lib.getPropertyString
			idleReads := 0
			b.lib.getPropertyString = func(handle uintptr, name *byte) unsafe.Pointer {
				if goStringFromC(unsafe.Pointer(name)) == "idle-active" {
					idleReads++
					switch idleReads {
					case 1:
						if tc.queueOnFirst {
							q.push(&mpvEvent{eventID: mpvEventIDPropertyChange, replyUserdata: staticMetadata}, false)
						}
					case 2:
						wave3LaneIPushEndFile(q, mpvEventEndFile{
							reason:                 mpvEndFileReasonRedirect,
							playlistEntryID:        10,
							playlistInsertID:       0,
							playlistInsertNumItems: 0,
						})
					}
				}
				return baseGetProp(handle, name)
			}

			b.pollStats()
			if idleReads < 2 {
				t.Fatalf("expected at least 2 idle-active reads, got %d", idleReads)
			}
			if snap := b.Snapshot(); snap.State != "loading" || snap.Error != "" {
				t.Fatalf("snapshot after second-read empty redirect = %+v, want loading without error", snap)
			}
			if got, want := b.activePlaylistEntries, []playlistEntryRange{{first: 11, count: 1}}; !slices.Equal(got, want) {
				t.Fatalf("active playlist entries = %v, want %v", got, want)
			}

			select {
			case <-subCh:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for subscriber notification")
			}
			subMu.Lock()
			defer subMu.Unlock()
			for _, snap := range seen {
				if snap.State == "failed" || snap.Error != "" {
					t.Fatalf("subscriber received spurious failure snapshot: %+v (all=%+v)", snap, seen)
				}
			}
		})
	}
}

// Regression test: when the event-drain budget is exhausted while an owned
// playlist sibling still remains, pollStats must defer failure publication to
// the next poll tick rather than publishing a false failed snapshot.
func TestPollStatsDefersFailureWhenDrainBudgetExhaustedWithSibling(t *testing.T) {
	props := map[string][]byte{
		"idle-active":          cString("no"),
		"core-idle":            cString("yes"),
		"playlist-playing-pos": cString("0"),
	}
	b, q := wave3LaneIBackend(props, 10)
	if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/stream", TimeoutSec: 60}); err != nil {
		t.Fatal(err)
	}
	b.activePlaylistEntries = append(b.activePlaylistEntries, playlistEntryRange{first: 11, count: 1})
	b.mergePlaylistEntryRangesLocked()

	b.pollStats()
	b.mu.Lock()
	b.loadStarted = time.Now().Add(-2 * time.Minute)
	b.mu.Unlock()
	props["idle-active"] = cString("yes")
	props["playlist-playing-pos"] = cString("-1")

	// Queue more than 16*64=1024 property-change events ahead of the redirect so
	// a single pollStats failure-reconcile drain hits its budget before reaching
	// END_FILE.
	for range 16*64 + 10 {
		q.push(&mpvEvent{eventID: mpvEventIDPropertyChange, replyUserdata: staticMetadata}, false)
	}
	wave3LaneIPushEndFile(q, mpvEventEndFile{
		reason:                 mpvEndFileReasonRedirect,
		playlistEntryID:        10,
		playlistInsertID:       0,
		playlistInsertNumItems: 0,
	})

	b.pollStats()
	if snap := b.Snapshot(); snap.State == "failed" || snap.Error != "" {
		t.Fatalf("pollStats published failure despite exhausted drain budget with sibling: %+v", snap)
	}

	// Next poll tick drains the remaining events and sees the redirect cleanly.
	for b.drainEvents() {
	}
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "loading" || snap.Error != "" {
		t.Fatalf("snapshot on next poll tick = %+v, want loading without error", snap)
	}
	if got, want := b.activePlaylistEntries, []playlistEntryRange{{first: 11, count: 1}}; !slices.Equal(got, want) {
		t.Fatalf("active playlist entries = %v, want %v", got, want)
	}
}

// wave3LaneIEndPlayback drives a backend into the ended-at-EOF state that
// libmpv reports with idle-active=yes. It returns the mutable property map so
// a test can model libmpv reacting to a later seek.
func wave3LaneIEndPlayback(t *testing.T, seekRC int32, seekCalls *int) (*Backend, map[string][]byte) {
	t.Helper()
	props := map[string][]byte{
		"playlist-playing-pos": cString("0"),
		"audio-codec-name":     cString("aac"),
	}
	q := &fakeMPVEventQueue{}
	lib := wave6TestLib(q, props)
	lib.command = func(uintptr, **byte) int32 {
		*seekCalls = *seekCalls + 1
		return seekRC
	}
	b := &Backend{handle: 1, lib: lib}
	b.loadFileWithEntryID = func(uintptr, string) (int64, int32) { return 42, 0 }
	if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/stream", TimeoutSec: 60}); err != nil {
		t.Fatal(err)
	}
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "playing" {
		t.Fatalf("initial snapshot = %+v, want playing", snap)
	}

	props["idle-active"] = cString("yes")
	props["eof-reached"] = cString("no")
	props["playlist-playing-pos"] = cString("-1")
	q.endFile(42, mpvEndFileReasonEOF, 0, false)
	b.drainEvents()
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "ended" || snap.Error != "" {
		t.Fatalf("EOF snapshot = %+v, want ended without error", snap)
	}
	return b, props
}

// libmpv rejects seek while it is idle after EOF. The rejected command must
// not clear the ended guard, or the next stats poll reports a load failure.
func TestFailedSeekOnEndedBackendKeepsEndedState(t *testing.T) {
	seekCalls := 0
	b, _ := wave3LaneIEndPlayback(t, -1, &seekCalls)

	b.Seek(10)
	if seekCalls != 1 {
		t.Fatalf("Seek issued %d commands, want 1", seekCalls)
	}
	if !b.endedEOF {
		t.Fatal("failed Seek cleared the ended guard")
	}
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "ended" || snap.Error != "" {
		t.Fatalf("snapshot after failed seek = %+v, want ended without error", snap)
	}
}

// An accepted seek resumes playback, so the ended guard is dropped and the
// stats poll follows libmpv back to "playing".
func TestSuccessfulSeekRevivesEndedBackend(t *testing.T) {
	seekCalls := 0
	b, props := wave3LaneIEndPlayback(t, 0, &seekCalls)

	b.Seek(10)
	if seekCalls != 1 {
		t.Fatalf("Seek issued %d commands, want 1", seekCalls)
	}
	if b.endedEOF {
		t.Fatal("accepted Seek retained the ended guard")
	}
	props["idle-active"] = cString("no")
	props["eof-reached"] = cString("no")
	props["playlist-playing-pos"] = cString("0")

	b.pollStats()
	if snap := b.Snapshot(); snap.State != "playing" || snap.Error != "" {
		t.Fatalf("snapshot after accepted seek = %+v, want playing without error", snap)
	}
}
