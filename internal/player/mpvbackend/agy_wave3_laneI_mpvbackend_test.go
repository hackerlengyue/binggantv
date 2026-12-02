//go:build linux || windows

package mpvbackend

import (
	"slices"
	"testing"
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

// Older libmpv releases (e.g. 0.35.1) emit MPV_END_FILE_REASON_REDIRECT without
// returning an entry ID from loadfile. An empty redirect must still fail
// immediately when mpv becomes idle, while leaving active sibling playback intact.
func TestUntrackedEmptyPlaylistRedirectFailsWhenIdle(t *testing.T) {
	t.Run("idle after empty redirect fails immediately", func(t *testing.T) {
		props := map[string][]byte{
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
			t.Fatalf("untracked empty redirect snapshot = %+v, want immediate %q failure", snap, loadFailureMessage)
		}
	})

	t.Run("active sibling stays loading", func(t *testing.T) {
		props := map[string][]byte{
			"idle-active":          cString("no"),
			"core-idle":            cString("yes"),
			"playlist-playing-pos": cString("0"),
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
			t.Fatalf("untracked empty redirect with active sibling snapshot = %+v, want loading without error", snap)
		}
	})

	t.Run("post-stop empty redirect ignored", func(t *testing.T) {
		props := map[string][]byte{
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
		"idle-active":          cString("yes"),
		"playlist-playing-pos": cString("-1"),
	}
	b, q := wave3LaneIBackend(props, 10)
	if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/stream", TimeoutSec: 60}); err != nil {
		t.Fatal(err)
	}
	// The sibling arrived through an earlier redirect of the same load.
	b.activePlaylistEntries = append(b.activePlaylistEntries, playlistEntryRange{first: 11, count: 2})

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
