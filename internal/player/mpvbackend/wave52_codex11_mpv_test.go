//go:build linux || windows

package mpvbackend

import (
	"testing"
	"time"
	"unsafe"

	"binggantv/internal/player"
)

// Regression test (Finding 2): after entry 10 fails, entry 11 is the only
// tracked playlist entry and awaitingPlaylistSibling is true. A busy event
// queue that exhausts the failure-reconciliation drain/pass budget must not
// publish a terminal failure for the awaited sibling.
func TestSoleAwaitedSiblingDefersFailureOnBusyEventQueue(t *testing.T) {
	props := map[string][]byte{
		"playlist":             cString(`[{"id":10},{"id":11}]`),
		"playlist-playing-pos": cString("0"),
		"core-idle":            cString("yes"),
		"audio-codec-name":     cString("aac"),
	}
	b, queue := wave3LaneIBackend(props, 0)
	if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/stream", TimeoutSec: 60}); err != nil {
		t.Fatal(err)
	}
	start := func(id int64) {
		queue.push(&mpvEvent{eventID: mpvEventIDStartFile, data: unsafe.Pointer(&id)}, false)
	}
	start(10)
	b.drainEvents()
	b.pollStats()
	if !b.sawBusy {
		t.Fatal("first entry never reached the load path")
	}

	queue.endFile(10, mpvEndFileReasonError, -13, false)
	props["idle-active"] = cString("yes")
	b.drainEvents()
	if !b.awaitingPlaylistSibling || len(b.activePlaylistEntries) != 1 || !b.ownsPlaylistEntry(11) {
		t.Fatalf("after entry 10 failed: awaiting=%t entries=%v", b.awaitingPlaylistSibling, b.activePlaylistEntries)
	}
	// Expire the sibling startup window: only the awaited entry keeps this
	// load alive, so failure publication must stay deferred while events are
	// still being reconciled.
	b.mu.Lock()
	b.loadStarted = time.Now().Add(-2 * time.Hour)
	b.mu.Unlock()
	for range 20000 {
		queue.push(&mpvEvent{eventID: mpvEventIDPropertyChange}, false)
	}
	b.pollStats()
	if snap := b.Snapshot(); snap.State == "failed" || snap.Error != "" {
		t.Fatalf("pollStats published failure for a sole awaited sibling: %+v", snap)
	}
	if !b.ownsPlaylistEntry(11) {
		t.Fatalf("sole awaited entry was retired: %v", b.activePlaylistEntries)
	}
}
