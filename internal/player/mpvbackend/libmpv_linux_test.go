package mpvbackend

import (
	"testing"
	"unsafe"

	"binggantv/internal/player"
)

func TestEndFileErrorOnlyAppliesToActiveLoad(t *testing.T) {
	const firstID, secondID = 41, 42
	entryID := int64(firstID)
	loadResult := int32(0)
	var events []*mpvEvent
	yes := cString("yes")
	b := &Backend{
		handle: 1,
		loadFileWithEntryID: func(uintptr, string) (int64, int32) {
			id := entryID
			entryID++
			return id, loadResult
		},
		lib: &mpvLib{
			command:           func(uintptr, **byte) int32 { return 0 },
			setPropertyString: func(uintptr, *byte, *byte) int32 { return 0 },
			getPropertyString: func(_ uintptr, name *byte) unsafe.Pointer {
				if goStringFromC(unsafe.Pointer(name)) == "idle-active" {
					return unsafe.Pointer(&yes[0])
				}
				return nil
			},
			free: func(unsafe.Pointer) {},
			waitEvent: func(uintptr, float64) unsafe.Pointer {
				if len(events) == 0 {
					return nil
				}
				event := events[0]
				events = events[1:]
				return unsafe.Pointer(event)
			},
		},
	}
	queueEndFile := func(end mpvEventEndFile) {
		events = append(events, &mpvEvent{
			eventID: mpvEventIDEndFile,
			data:    unsafe.Pointer(&end),
		})
	}
	endFileError := func(id int64) {
		queueEndFile(mpvEventEndFile{reason: mpvEndFileReasonError, err: -13, playlistEntryID: id})
	}
	req := player.BackendOpenRequest{URL: "https://example.test/stream"}
	open := func() {
		t.Helper()
		if err := b.Open(req); err != nil {
			t.Fatal(err)
		}
	}

	open()
	endFileError(firstID)
	queueEndFile(mpvEventEndFile{
		reason: mpvEndFileReasonRedirect, playlistEntryID: firstID,
		playlistInsertID: 101, playlistInsertNumItems: 2,
	})
	endFileError(101)
	open() // Reopening the same URL creates a different playlist entry.
	b.drainEvents()
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "loading" || snap.Error != "" {
		t.Errorf("previous entry's error affected the new load: state=%q error=%q", snap.State, snap.Error)
	}

	queueEndFile(mpvEventEndFile{
		reason: mpvEndFileReasonRedirect, playlistEntryID: secondID,
		playlistInsertID: 103, playlistInsertNumItems: 2,
	})
	b.drainEvents() // Its redirected entries can arrive in a separate poll.
	endFileError(104)
	b.drainEvents()
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "loading" || snap.Error != "" {
		t.Errorf("first owned error failed the surviving sibling: state=%q error=%q", snap.State, snap.Error)
	}
	endFileError(103)
	b.drainEvents()
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "failed" || snap.Error == "" {
		t.Errorf("error after playlist exhaustion was lost: state=%q error=%q", snap.State, snap.Error)
	}

	b.Stop()
	endFileError(104)
	b.drainEvents()
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "idle" || snap.Error != "" {
		t.Errorf("stopped entry's error resurrected playback: state=%q error=%q", snap.State, snap.Error)
	}

	open()
	endFileError(entryID - 1)
	b.drainEvents()
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "failed" || snap.Error == "" {
		t.Errorf("active load's direct error was lost: state=%q error=%q", snap.State, snap.Error)
	}
	endFileError(entryID - 1)
	loadResult = -4
	if err := b.Open(req); err == nil {
		t.Fatal("failed loadfile returned success")
	}
	endFileError(entryID - 1)
	b.drainEvents()
	b.pollStats()
	if snap := b.Snapshot(); snap.Error != "" {
		t.Errorf("queued event after loadfile failed set a playback error %q", snap.Error)
	}
}
