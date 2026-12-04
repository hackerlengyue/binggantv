package subtitle

import (
	"testing"
	"time"
)

func BenchmarkSortedCueGap100K(b *testing.B) {
	cues := make([]Cue, 100000)
	for i := range cues {
		cues[i] = Cue{Start: time.Duration(2 * i), End: time.Duration(2*i + 1)}
	}
	idx := NewSortedCueIndex(cues)
	for b.Loop() {
		if idx.At(199997) != nil {
			b.Fatal("unexpected cue")
		}
	}
}

func TestIndexedCueIdentity(t *testing.T) {
	cues := []Cue{{Start: 0, End: 20}, {Start: 2, End: 4}, {Start: 2, End: 8}, {Start: 12, End: 14}}
	idx := NewSortedCueIndex(cues)
	for pos := time.Duration(-1); pos <= 22; pos++ {
		if idx.At(pos) != CueAtSorted(cues, pos) {
			t.Fatalf("different cue at %v", pos)
		}
	}
}

func TestSortedCueIndexOverlappingCuesAndTransitions(t *testing.T) {
	cues := []Cue{
		{Start: 1 * time.Second, End: 4 * time.Second, Text: "Speaker A"},
		{Start: 2 * time.Second, End: 3 * time.Second, Text: "Speaker B"},
		{Start: 5 * time.Second, End: 7 * time.Second, Text: "Twin 1"},
		{Start: 5 * time.Second, End: 7 * time.Second, Text: "Twin 2"},
	}
	idx := NewSortedCueIndex(cues)

	cases := []struct {
		pos         time.Duration
		wantIndices []int
		wantTexts   []string
		wantNext    time.Duration
		wantHasNext bool
	}{
		{500 * time.Millisecond, nil, nil, 1 * time.Second, true},
		{1 * time.Second, []int{0}, []string{"Speaker A"}, 2 * time.Second, true},
		{2 * time.Second, []int{0, 1}, []string{"Speaker A", "Speaker B"}, 3 * time.Second, true},
		{2500 * time.Millisecond, []int{0, 1}, []string{"Speaker A", "Speaker B"}, 3 * time.Second, true},
		{3 * time.Second, []int{0}, []string{"Speaker A"}, 4 * time.Second, true},
		{4 * time.Second, nil, nil, 5 * time.Second, true},
		{5 * time.Second, []int{2, 3}, []string{"Twin 1", "Twin 2"}, 7 * time.Second, true},
		{6 * time.Second, []int{2, 3}, []string{"Twin 1", "Twin 2"}, 7 * time.Second, true},
		{7 * time.Second, nil, nil, 0, false},
	}

	for _, tc := range cases {
		gotIdx, gotNext, gotHasNext := idx.ActiveIndices(tc.pos, nil)
		if len(gotIdx) != len(tc.wantIndices) {
			t.Fatalf("ActiveIndices(%v) = %v, want %v", tc.pos, gotIdx, tc.wantIndices)
		}
		for i := range gotIdx {
			if gotIdx[i] != tc.wantIndices[i] {
				t.Fatalf("ActiveIndices(%v)[%d] = %d, want %d", tc.pos, i, gotIdx[i], tc.wantIndices[i])
			}
		}
		if gotHasNext != tc.wantHasNext || (gotHasNext && gotNext != tc.wantNext) {
			t.Fatalf("ActiveIndices(%v) next = (%v, %v), want (%v, %v)", tc.pos, gotNext, gotHasNext, tc.wantNext, tc.wantHasNext)
		}

		all := idx.AllAt(tc.pos)
		sorted := CuesAtSorted(cues, tc.pos)
		if len(all) != len(tc.wantTexts) || len(sorted) != len(tc.wantTexts) {
			t.Fatalf("pos=%v AllAt=%d CuesAtSorted=%d, want %d", tc.pos, len(all), len(sorted), len(tc.wantTexts))
		}
		for i, want := range tc.wantTexts {
			if all[i].Text != want || sorted[i].Text != want || all[i] != &cues[tc.wantIndices[i]] {
				t.Fatalf("pos=%v cue[%d] = (%q, %q), want %q", tc.pos, i, all[i].Text, sorted[i].Text, want)
			}
		}
	}

	// Unsorted input to CuesAt still returns active cues in ascending start order.
	unsorted := []Cue{
		{Start: 2 * time.Second, End: 3 * time.Second, Text: "Speaker B"},
		{Start: 1 * time.Second, End: 4 * time.Second, Text: "Speaker A"},
	}
	gotUnsorted := CuesAt(unsorted, 2500*time.Millisecond)
	if len(gotUnsorted) != 2 || gotUnsorted[0].Text != "Speaker A" || gotUnsorted[1].Text != "Speaker B" {
		t.Fatalf("CuesAt(unsorted, 2.5s) = %+v, want [Speaker A, Speaker B]", gotUnsorted)
	}
}

func TestASSDrawingMode(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{`{\p1}m 0 0 l 3 4`, ""},
		{`start{\b1\p2}m 0 0{\bord1} l 5 6{\p0} end`, "start end"},
		{`a{\pbo10}b{p1}c`, "abc"},
	} {
		got, _ := formatASSText(tc.raw, nil)
		if got != tc.want {
			t.Errorf("%q produced %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestSortedCueIndexSublinearWithLongSpanningCue(t *testing.T) {
	const total = 10000
	cues := make([]Cue, total)
	// Cue #0 spans the entire 2-hour movie, keeping prefix maxEnd > pos everywhere.
	cues[0] = Cue{Start: 0, End: 2 * time.Hour, Text: "2h Banner"}
	for i := 1; i < total-1; i++ {
		st := time.Duration(i) * 300 * time.Millisecond
		cues[i] = Cue{Start: st, End: st + 100*time.Millisecond, Text: "expired"}
	}
	cues[total-1] = Cue{Start: time.Hour, End: time.Hour + 2*time.Second, Text: "Current Line"}

	idx := NewSortedCueIndex(cues)

	// Query at 1h+1s: ONLY cue #0 and cue #9999 are active despite 9,998 expired
	// cues between them. Segment tree MUST prune all expired subtrees in O(log N + K).
	pos := time.Hour + time.Second
	got, next, hasNext, visited := idx.activeIndicesCounted(pos, nil)
	if len(got) != 2 || got[0] != 0 || got[1] != total-1 {
		t.Fatalf("ActiveIndices(%v) = %v, want [0, %d]", pos, got, total-1)
	}
	if !hasNext || next != time.Hour+2*time.Second {
		t.Fatalf("nextChange = (%v, %v), want (%v, true)", next, hasNext, time.Hour+2*time.Second)
	}
	if visited > 64 {
		t.Fatalf("ActiveIndices visited %d nodes for 2 active cues in %d total cues, want <= 64 (sublinear)", visited, total)
	}

	// Verify At() also handles the long banner + short current cue + gap accurately.
	if cur := idx.At(pos); cur != &cues[total-1] {
		t.Fatalf("At(%v) = %v, want cue %d", pos, cur, total-1)
	}
	if bannerOnly := idx.At(55 * time.Minute); bannerOnly != &cues[0] {
		t.Fatalf("At(55m) = %v, want cue 0", bannerOnly)
	}
	if afterAll := idx.At(3 * time.Hour); afterAll != nil {
		t.Fatalf("At(3h) = %v, want nil", afterAll)
	}

	// Parity check against linear CuesAtSorted / CueAtSorted on dense overlaps & duplicates.
	parityCues := []Cue{
		{Start: 0, End: 100 * time.Second, Text: "long"},
		{Start: 10 * time.Second, End: 12 * time.Second, Text: "dup-short"},
		{Start: 10 * time.Second, End: 15 * time.Second, Text: "dup-mid"},
		{Start: 10 * time.Second, End: 20 * time.Second, Text: "dup-long"},
		{Start: 13 * time.Second, End: 14 * time.Second, Text: "nested"},
		{Start: 50 * time.Second, End: 52 * time.Second, Text: "late"},
	}
	pIdx := NewSortedCueIndex(parityCues)
	for sec := -1; sec <= 105; sec++ {
		at := time.Duration(sec) * time.Second
		if gotAt, wantAt := pIdx.At(at), CueAtSorted(parityCues, at); gotAt != wantAt {
			t.Fatalf("At(%v) = %v, want %v", at, gotAt, wantAt)
		}
		gotAll, wantAll := pIdx.AllAt(at), CuesAtSorted(parityCues, at)
		if len(gotAll) != len(wantAll) {
			t.Fatalf("AllAt(%v) len = %d, want %d", at, len(gotAll), len(wantAll))
		}
		for i := range gotAll {
			if gotAll[i] != wantAll[i] {
				t.Fatalf("AllAt(%v)[%d] = %v, want %v", at, i, gotAll[i], wantAll[i])
			}
		}
	}
}
