//go:build linux

package mpvbackend

import (
	"errors"
	"slices"
	"testing"
	"unsafe"
)

func TestPlaylistErrorEndsWithNextLoadedEntry(t *testing.T) {
	q := &fakeMPVEventQueue{}
	props := map[string][]byte{
		"playlist-playing-pos": cString("1"),
		"core-idle":            cString("yes"),
		"width":                cString("1280"),
		"height":               cString("720"),
	}
	b := &Backend{
		handle:              1,
		lib:                 wave6TestLib(q, props),
		loadFileWithEntryID: func(uintptr, string) (int64, int32) { return 42, 0 },
	}
	wave6Open(t, b)
	redirect := mpvEventEndFile{reason: mpvEndFileReasonRedirect, playlistEntryID: 42, playlistInsertID: 101, playlistInsertNumItems: 2}
	q.push(&mpvEvent{eventID: mpvEventIDEndFile, data: unsafe.Pointer(&redirect)}, false)
	q.endFile(101, mpvEndFileReasonError, -13, false)
	poll := func(state string) {
		t.Helper()
		b.drainEvents()
		b.pollStats()
		snap := b.Snapshot()
		if snap.State != state || (snap.Error != "") != (state == "failed") || (state == "playing" && snap.Width != 1280) {
			t.Fatalf("want %s, got %+v", state, snap)
		}
	}
	start := func(id int64) {
		q.push(&mpvEvent{eventID: mpvEventIDStartFile, data: unsafe.Pointer(&id)}, false)
	}
	loaded := func() { q.push(&mpvEvent{eventID: mpvEventIDFileLoaded}, false) }
	poll("loading")
	start(102)
	poll("loading")
	loaded()
	props["core-idle"] = cString("no")
	poll("playing")

	// A terminal error on a replacement load survives both repeated polls
	// and a queued FILE_LOADED belonging to the previous playlist.
	b.loadFileWithEntryID = func(uintptr, string) (int64, int32) { return 201, 0 }
	wave6Open(t, b)
	q.endFile(201, mpvEndFileReasonError, -5, false)
	poll("failed")
	start(102)
	loaded()
	poll("failed")
	poll("failed")
}

func TestLinuxDiscoveryClosesIncompatibleCandidate(t *testing.T) {
	for _, env := range libMPVOverrideEnv {
		t.Setenv(env, "")
	}
	var attempts []string
	var closed []uintptr
	open := func(path string, flags int) (uintptr, error) {
		attempts = append(attempts, path)
		return uintptr(len(attempts)), nil
	}
	closeLib := func(handle uintptr) error {
		closed = append(closed, handle)
		return nil
	}
	bind := func(handle uintptr, lib *mpvLib) error {
		lib.create = func() uintptr { return handle }
		if handle == 1 {
			return errors.New("missing mpv_render_context_create")
		}
		return nil
	}
	lib, err := loadLinuxMPV(open, bind, closeLib)
	if err != nil || lib == nil || lib.create() != 2 || len(attempts) != 2 || !slices.Equal(closed, []uintptr{1}) {
		t.Fatalf("candidate selection: lib=%v err=%v attempted=%v closed=%v", lib, err, attempts, closed)
	}
}
