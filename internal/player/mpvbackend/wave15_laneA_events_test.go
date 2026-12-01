//go:build linux || windows

package mpvbackend

import (
	"slices"
	"testing"
	"unsafe"
)

func TestRedirectedPlaylistRetiresIDsAndCoalescesRanges(t *testing.T) {
	b, emit := playlistRedirectTestBackend([]playlistEntryRange{{first: 10, count: 5}, {first: 18, count: 2}})
	emit(mpvEventEndFile{
		reason: mpvEndFileReasonRedirect, playlistEntryID: 12,
		playlistInsertID: 14, playlistInsertNumItems: 4,
	})
	want := []playlistEntryRange{{first: 10, count: 2}, {first: 13, count: 7}}
	if got := b.activePlaylistEntries; !slices.Equal(got, want) {
		t.Fatalf("active ranges after redirect = %v, want %v", got, want)
	}
	emit(mpvEventEndFile{reason: mpvEndFileReasonEOF, playlistEntryID: 12})
	if b.endedEOF {
		t.Fatal("redirected entry still receives EOF events")
	}

	emit(mpvEventEndFile{reason: mpvEndFileReasonRedirect, playlistEntryID: 13})
	want[1] = playlistEntryRange{first: 14, count: 6}
	if got := b.activePlaylistEntries; !slices.Equal(got, want) {
		t.Fatalf("active ranges after empty redirect = %v, want %v", got, want)
	}
	emit(mpvEventEndFile{reason: mpvEndFileReasonEOF, playlistEntryID: 19})
	if !b.endedEOF {
		t.Fatal("surviving sibling no longer receives EOF events")
	}
}

func TestRedirectedPlaylistCapsFragmentedRanges(t *testing.T) {
	b, emit := playlistRedirectTestBackend([]playlistEntryRange{{first: 1, count: 1}})
	id := int64(1)
	for range maxActivePlaylistRanges + 32 {
		emit(mpvEventEndFile{
			reason: mpvEndFileReasonRedirect, playlistEntryID: id,
			playlistInsertID: id + 4, playlistInsertNumItems: 2,
		})
		id += 4
		if got := len(b.activePlaylistEntries); got > maxActivePlaylistRanges {
			t.Fatalf("tracked %d ranges, cap is %d", got, maxActivePlaylistRanges)
		}
	}
	if got := len(b.activePlaylistEntries); got != maxActivePlaylistRanges {
		t.Fatalf("tracked %d ranges, want %d", got, maxActivePlaylistRanges)
	}
	emit(mpvEventEndFile{reason: mpvEndFileReasonEOF, playlistEntryID: id})
	if !b.endedEOF {
		t.Fatal("newest inserted entry was lost after reaching the cap")
	}
}

func playlistRedirectTestBackend(ranges []playlistEntryRange) (*Backend, func(mpvEventEndFile)) {
	var pending *mpvEvent
	b := &Backend{
		handle:                1,
		activePlaylistEntries: ranges,
		lib: &mpvLib{waitEvent: func(uintptr, float64) unsafe.Pointer {
			event := pending
			pending = nil
			return unsafe.Pointer(event)
		}},
	}
	return b, func(end mpvEventEndFile) {
		pending = &mpvEvent{eventID: mpvEventIDEndFile, data: unsafe.Pointer(&end)}
		b.drainEvents()
	}
}
