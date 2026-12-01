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
