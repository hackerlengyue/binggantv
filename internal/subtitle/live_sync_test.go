package subtitle

import (
	"fmt"
	"testing"
	"time"
)

func liveSyncCue(start, end time.Duration, text string) Cue {
	return Cue{Start: start, End: end, Text: text}
}

func liveSyncAssertText(t *testing.T, idx *LiveCueIndex, pos time.Duration, offsetMs int, want string) {
	t.Helper()
	if got := idx.ActiveText(pos, offsetMs); got != want {
		t.Fatalf("ActiveText(%v, %d) = %q, want %q", pos, offsetMs, got, want)
	}
}

func liveSyncAssertNext(t *testing.T, idx *LiveCueIndex, pos time.Duration, offsetMs int, want time.Duration) {
	t.Helper()
	got, ok := idx.NextChangeAfter(pos, offsetMs)
	if !ok {
		t.Fatalf("NextChangeAfter(%v, %d) reported no change, want %v", pos, offsetMs, want)
	}
	if got != want {
		t.Fatalf("NextChangeAfter(%v, %d) = %v, want %v", pos, offsetMs, got, want)
	}
}

func liveSyncAssertNoNext(t *testing.T, idx *LiveCueIndex, pos time.Duration, offsetMs int) {
	t.Helper()
	if got, ok := idx.NextChangeAfter(pos, offsetMs); ok {
		t.Fatalf("NextChangeAfter(%v, %d) = %v, want no change", pos, offsetMs, got)
	}
}

func TestLiveCueIndexEmpty(t *testing.T) {
	idx := NewLiveCueIndex(nil)
	if idx == nil {
		t.Fatal("NewLiveCueIndex(nil) returned nil")
	}
	if idx.Len() != 0 {
		t.Fatalf("Len() = %d, want 0", idx.Len())
	}
	liveSyncAssertText(t, idx, 0, 0, "")
	liveSyncAssertText(t, idx, -time.Hour, 1234, "")
	liveSyncAssertNoNext(t, idx, 0, 0)
	liveSyncAssertNoNext(t, idx, -time.Hour, -500)

	// A nil index behaves like an empty one; callers can skip nil checks.
	var nilIdx *LiveCueIndex
	if got := nilIdx.ActiveText(0, 0); got != "" {
		t.Fatalf("nil index ActiveText = %q, want empty", got)
	}
	if got, ok := nilIdx.NextChangeAfter(0, 0); ok {
		t.Fatalf("nil index NextChangeAfter = %v, want no change", got)
	}
	if nilIdx.Len() != 0 {
		t.Fatalf("nil index Len() = %d, want 0", nilIdx.Len())
	}
}

func TestLiveCueIndexSingleCue(t *testing.T) {
	idx := NewLiveCueIndex([]Cue{liveSyncCue(time.Second, 3*time.Second, "Hello\n\n  World  \n")})
	if idx.Len() != 1 {
		t.Fatalf("Len() = %d, want 1", idx.Len())
	}

	cases := []struct {
		pos  time.Duration
		want string
	}{
		{-time.Second, ""},
		{0, ""},
		{999 * time.Millisecond, ""},
		{time.Second, "Hello\nWorld"},
		{2 * time.Second, "Hello\nWorld"},
		{3*time.Second - time.Nanosecond, "Hello\nWorld"},
		{3 * time.Second, ""},
		{time.Hour, ""},
	}
	for _, tc := range cases {
		liveSyncAssertText(t, idx, tc.pos, 0, tc.want)
	}

	liveSyncAssertNext(t, idx, 0, 0, time.Second)
	liveSyncAssertNext(t, idx, time.Second, 0, 3*time.Second)
	liveSyncAssertNext(t, idx, 3*time.Second-time.Nanosecond, 0, 3*time.Second)
	liveSyncAssertNext(t, idx, -time.Hour, 0, time.Second)
	liveSyncAssertNoNext(t, idx, 3*time.Second, 0)
	liveSyncAssertNoNext(t, idx, time.Hour, 0)
}

func TestLiveCueIndexUnsortedInput(t *testing.T) {
	cues := []Cue{
		liveSyncCue(2*time.Second, 4*time.Second, "B"),
		liveSyncCue(0, 2*time.Second, "A"),
		liveSyncCue(time.Second, 3*time.Second, "C"),
		liveSyncCue(time.Second, 3*time.Second, "D"),
	}
	idx := NewLiveCueIndex(cues)
	if idx.Len() != 4 {
		t.Fatalf("Len() = %d, want 4", idx.Len())
	}

	liveSyncAssertText(t, idx, 1500*time.Millisecond, 0, "A\nC\nD")
	liveSyncAssertText(t, idx, 2500*time.Millisecond, 0, "C\nD\nB")
	liveSyncAssertText(t, idx, 3500*time.Millisecond, 0, "B")

	wantStarts := []time.Duration{2 * time.Second, 0, time.Second, time.Second}
	for i := range cues {
		if cues[i].Start != wantStarts[i] {
			t.Fatalf("NewLiveCueIndex reordered the caller's slice at %d: %v, want %v", i, cues[i].Start, wantStarts[i])
		}
	}
}

func TestLiveCueIndexDefensiveCopy(t *testing.T) {
	cues := []Cue{liveSyncCue(0, 2*time.Second, "Original")}
	idx := NewLiveCueIndex(cues)

	cues[0].Start = 10 * time.Second
	cues[0].End = 20 * time.Second
	cues[0].Text = "Changed"

	liveSyncAssertText(t, idx, time.Second, 0, "Original")
	liveSyncAssertText(t, idx, 10*time.Second, 0, "")
}

func TestLiveCueIndexOverlappingCues(t *testing.T) {
	idx := NewLiveCueIndex([]Cue{
		liveSyncCue(0, 4*time.Second, "A"),
		liveSyncCue(time.Second, 6*time.Second, "B"),
		liveSyncCue(3*time.Second, 5*time.Second, "B"),
	})

	liveSyncAssertText(t, idx, 500*time.Millisecond, 0, "A")
	liveSyncAssertText(t, idx, 1500*time.Millisecond, 0, "A\nB")
	liveSyncAssertText(t, idx, 3500*time.Millisecond, 0, "A\nB")
	liveSyncAssertText(t, idx, 4500*time.Millisecond, 0, "B")
	liveSyncAssertText(t, idx, 5500*time.Millisecond, 0, "B")
	liveSyncAssertText(t, idx, 6*time.Second, 0, "")
}

func TestLiveCueIndexLongCueNotMissed(t *testing.T) {
	cues := []Cue{liveSyncCue(0, 200*time.Second, "Background")}
	for i := 1; i <= 99; i++ {
		cues = append(cues, liveSyncCue(
			time.Duration(i*2)*time.Second,
			time.Duration(i*2)*time.Second+500*time.Millisecond,
			fmt.Sprintf("short %d", i),
		))
	}
	idx := NewLiveCueIndex(cues)

	// Every short cue before 150.6s has ended (short 75 ran until 150.5s), but
	// the long cue must still be found by the binary search; a backward walk
	// that stops at the first ended cue would miss it.
	liveSyncAssertText(t, idx, 150*time.Second+600*time.Millisecond, 0, "Background")
	liveSyncAssertText(t, idx, 98*time.Second+100*time.Millisecond, 0, "Background\nshort 49")
	liveSyncAssertText(t, idx, 198*time.Second+400*time.Millisecond, 0, "Background\nshort 99")
	liveSyncAssertText(t, idx, 200*time.Second, 0, "")
}

func TestLiveCueIndexDedupAndBlankLines(t *testing.T) {
	idx := NewLiveCueIndex([]Cue{
		liveSyncCue(0, 5*time.Second, "  Same  \n\nA\n"),
		liveSyncCue(time.Second, 6*time.Second, "Same\nB\n   \n"),
	})
	liveSyncAssertText(t, idx, 2*time.Second, 0, "Same\nA\nB")
	liveSyncAssertText(t, idx, 500*time.Millisecond, 0, "Same\nA")

	crlf := NewLiveCueIndex([]Cue{liveSyncCue(0, time.Second, "Line one\r\nLine two\r\n")})
	liveSyncAssertText(t, crlf, 0, 0, "Line one\nLine two")
}

func TestLiveCueIndexOffsets(t *testing.T) {
	idx := NewLiveCueIndex([]Cue{liveSyncCue(10*time.Second, 12*time.Second, "Delayed")})

	cases := []struct {
		pos      time.Duration
		offsetMs int
		want     string
	}{
		{9 * time.Second, 1000, "Delayed"},
		{9 * time.Second, 999, ""},
		{9*time.Second + time.Millisecond, 999, "Delayed"},
		{12 * time.Second, -1000, "Delayed"},
		{13 * time.Second, -1000, ""},
		{12 * time.Second, -999, "Delayed"},
		{13 * time.Second, -1001, "Delayed"},
		{12*time.Second - time.Millisecond, 1, ""},
		{12*time.Second - time.Millisecond, 0, "Delayed"},
		{10 * time.Second, -1, ""},
		{11 * time.Second, -2000, ""},
		{9 * time.Second, 3000, ""},
		{-time.Second, 11000, "Delayed"},
	}
	for _, tc := range cases {
		liveSyncAssertText(t, idx, tc.pos, tc.offsetMs, tc.want)
	}
}

func TestLiveCueIndexNextChangeAfterOffsets(t *testing.T) {
	idx := NewLiveCueIndex([]Cue{liveSyncCue(10*time.Second, 12*time.Second, "A")})

	// t = 11s, the cue ends at 12s, which is 6s after the media position.
	liveSyncAssertNext(t, idx, 5*time.Second, 6000, 6*time.Second)
	// t = 3s, the cue starts at 10s, which is 15s after the media position.
	liveSyncAssertNext(t, idx, 8*time.Second, -5000, 15*time.Second)
	// t = 0.5s.
	liveSyncAssertNext(t, idx, 0, 500, 9500*time.Millisecond)
	// t = 9.5s.
	liveSyncAssertNext(t, idx, 9*time.Second, 500, 9500*time.Millisecond)

	liveSyncAssertNoNext(t, idx, 6*time.Second, 6000)
	liveSyncAssertNoNext(t, idx, 10*time.Second, 6000)
}

func TestLiveCueIndexBoundaries(t *testing.T) {
	idx := NewLiveCueIndex([]Cue{
		liveSyncCue(0, time.Second, "A"),
		liveSyncCue(time.Second, 2*time.Second, "B"),
	})

	liveSyncAssertText(t, idx, 0, 0, "A")
	liveSyncAssertText(t, idx, time.Second-time.Nanosecond, 0, "A")
	liveSyncAssertText(t, idx, time.Second, 0, "B")
	liveSyncAssertText(t, idx, 2*time.Second-time.Nanosecond, 0, "B")
	liveSyncAssertText(t, idx, 2*time.Second, 0, "")

	liveSyncAssertNext(t, idx, 0, 0, time.Second)
	liveSyncAssertNext(t, idx, time.Second, 0, 2*time.Second)
	liveSyncAssertNoNext(t, idx, 2*time.Second, 0)
}

func TestLiveCueIndexNextChangeSkipsUnchangedText(t *testing.T) {
	// The second cue starts while the first is showing the same line, so 3s
	// and 5s must not be reported: the visible text stays "Hi" until 7s.
	idx := NewLiveCueIndex([]Cue{
		liveSyncCue(0, 5*time.Second, "Hi"),
		liveSyncCue(3*time.Second, 7*time.Second, "Hi"),
	})
	liveSyncAssertText(t, idx, 0, 0, "Hi")
	liveSyncAssertText(t, idx, 6*time.Second, 0, "Hi")
	liveSyncAssertText(t, idx, 7*time.Second, 0, "")
	liveSyncAssertNext(t, idx, 0, 0, 7*time.Second)
	liveSyncAssertNext(t, idx, 4*time.Second, 0, 7*time.Second)
	liveSyncAssertNoNext(t, idx, 7*time.Second, 0)

	// A cue that ends without removing a visible line is not a change either.
	idx = NewLiveCueIndex([]Cue{
		liveSyncCue(0, 5*time.Second, "X\nY"),
		liveSyncCue(time.Second, 4*time.Second, "X"),
	})
	liveSyncAssertText(t, idx, 4*time.Second+time.Millisecond, 0, "X\nY")
	liveSyncAssertNext(t, idx, 0, 0, 5*time.Second)
	liveSyncAssertNoNext(t, idx, 5*time.Second, 0)
}

func TestLiveCueIndexNextChangeInvariant(t *testing.T) {
	cues := []Cue{
		liveSyncCue(0, 2*time.Second, "one"),
		liveSyncCue(1500*time.Millisecond, 3500*time.Millisecond, "two\nshared"),
		liveSyncCue(3*time.Second, 5*time.Second, "shared"),
		liveSyncCue(5*time.Second, 6*time.Second, "three"),
		liveSyncCue(6*time.Second, 6*time.Second, "invalid"),
		liveSyncCue(7*time.Second, 8*time.Second, "one"),
		liveSyncCue(9*time.Second, 10*time.Second, "   "),
	}
	idx := NewLiveCueIndex(cues)
	if idx.Len() != 5 {
		t.Fatalf("Len() = %d, want 5 (invalid and blank cues are skipped)", idx.Len())
	}

	for _, offsetMs := range []int{0, 250, -750} {
		pos := -time.Second
		prev := idx.ActiveText(pos, offsetMs)
		events := 0
		for ; events < 32; events++ {
			next, ok := idx.NextChangeAfter(pos, offsetMs)
			if !ok {
				for _, probe := range []time.Duration{pos + time.Millisecond, 30 * time.Second} {
					if got := idx.ActiveText(probe, offsetMs); got != prev {
						t.Fatalf("offset %d: no change reported after %v but text at %v is %q, want %q", offsetMs, pos, probe, got, prev)
					}
				}
				break
			}
			if next <= pos {
				t.Fatalf("offset %d: NextChangeAfter(%v) = %v, which is not after pos", offsetMs, pos, next)
			}
			got := idx.ActiveText(next, offsetMs)
			if got == prev {
				t.Fatalf("offset %d: NextChangeAfter(%v) = %v but text is still %q", offsetMs, pos, next, prev)
			}
			for _, probe := range []time.Duration{pos, pos + (next-pos)/2, next - time.Nanosecond} {
				if between := idx.ActiveText(probe, offsetMs); between != prev {
					t.Fatalf("offset %d: text changed to %q at %v before the reported change at %v (was %q)", offsetMs, between, probe, next, prev)
				}
			}
			pos, prev = next, got
		}
		if events >= 32 {
			t.Fatalf("offset %d: NextChangeAfter did not settle after 32 changes", offsetMs)
		}
	}
}

func TestLiveCueIndexUsesTextOnly(t *testing.T) {
	idx := NewLiveCueIndex([]Cue{{Start: 0, End: time.Second, Text: "Original", Translated: "译文"}})
	liveSyncAssertText(t, idx, 0, 0, "Original")
}

func liveSyncBenchCues(n int) []Cue {
	cues := make([]Cue, 0, n)
	for i := 0; i < n; i++ {
		start := time.Duration(i) * 2 * time.Second
		cues = append(cues, Cue{Start: start, End: start + 2500*time.Millisecond, Text: fmt.Sprintf("line %d", i)})
	}
	return cues
}

func BenchmarkLiveCueIndexActiveText(b *testing.B) {
	idx := NewLiveCueIndex(liveSyncBenchCues(10000))
	pos := 10001 * time.Second // inside exactly one single-line cue
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = idx.ActiveText(pos, 250)
	}
}

func BenchmarkLiveCueIndexActiveTextOverlapping(b *testing.B) {
	idx := NewLiveCueIndex(liveSyncBenchCues(10000))
	pos := 10000 * time.Second // two overlapping cues
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = idx.ActiveText(pos, 250)
	}
}

func BenchmarkLiveCueIndexNextChangeAfter(b *testing.B) {
	idx := NewLiveCueIndex(liveSyncBenchCues(10000))
	pos := 10000 * time.Second // two overlapping cues
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = idx.NextChangeAfter(pos, 250)
	}
}

func TestLiveCueIndexUnreachableOffsetBoundary(t *testing.T) {
	const end = time.Duration(1<<63 - 1)
	idx := NewLiveCueIndex([]Cue{liveSyncCue(end-time.Millisecond, end, "last cue")})
	liveSyncAssertNoNext(t, idx, end-3*time.Millisecond, -2)
	liveSyncAssertNext(t, idx, end-time.Millisecond, -1, end)
}
