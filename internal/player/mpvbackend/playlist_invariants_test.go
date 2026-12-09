//go:build linux || windows

package mpvbackend

import (
	"math/rand/v2"
	"testing"
)

// TestProp_PlaylistEntryRetirement verifies M3 on the real Backend playlist
// range tracker: insertion, merging, arbitrary-order retirement, ownership
// soundness, and bounded fragmentation truncation.
func TestProp_PlaylistEntryRetirement(t *testing.T) {
	rng := rand.New(rand.NewPCG(707, 808))

	for trial := 0; trial < 100; trial++ {
		var b Backend
		owned := make(map[int64]bool)
		var nextID int64 = 1

		// Seed initial load entry.
		b.activePlaylistEntries = []playlistEntryRange{{first: nextID, count: 1}}
		b.maxPlaylistEntryID = nextID
		owned[nextID] = true
		nextID++

		for step := 0; step < 60; step++ {
			switch rng.IntN(3) {
			case 0: // Redirect / playlist expansion inserting a contiguous range.
				count := int32(1 + rng.IntN(8))
				// Pick an existing owned ID to redirect (or 0 if empty).
				var srcID int64
				for id := range owned {
					srcID = id
					break
				}
				if srcID == 0 {
					continue
				}
				first := nextID
				nextID += int64(count) + int64(rng.IntN(3)) // optional gap
				b.redirectPlaylistEntry(&mpvEventEndFile{
					playlistEntryID:        srcID,
					playlistInsertID:       first,
					playlistInsertNumItems: count,
				})
				delete(owned, srcID)
				for k := int64(0); k < int64(count); k++ {
					owned[first+k] = true
				}
			default: // Retire a random owned entry (or unknown ID).
				var target int64 = nextID + 5
				if len(owned) > 0 && rng.IntN(4) != 0 {
					for id := range owned {
						target = id
						break
					}
				}
				b.retirePlaylistEntry(target)
				delete(owned, target)
			}

			// Structural invariants: strictly sorted, non-overlapping, non-empty ranges within cap.
			if len(b.activePlaylistEntries) > maxActivePlaylistRanges {
				t.Fatalf("trial %d step %d: ranges %d > max %d", trial, step, len(b.activePlaylistEntries), maxActivePlaylistRanges)
			}
			for i, r := range b.activePlaylistEntries {
				if r.count <= 0 {
					t.Fatalf("trial %d step %d: zero/negative range count %+v", trial, step, r)
				}
				if i > 0 {
					prev := b.activePlaylistEntries[i-1]
					if prev.first+prev.count > r.first {
						t.Fatalf("trial %d step %d: overlapping/unsorted ranges %+v and %+v", trial, step, prev, r)
					}
				}
			}
			// Exact set equality whenever truncation hasn't occurred.
			if !b.activePlaylistRangesTruncated {
				for id := int64(1); id <= nextID+2; id++ {
					if got := b.ownsPlaylistEntry(id); got != owned[id] {
						t.Fatalf("trial %d step %d: ownsPlaylistEntry(%d) = %v, model = %v (ranges=%+v)",
							trial, step, id, got, owned[id], b.activePlaylistEntries)
					}
				}
			}
		}
	}
}
