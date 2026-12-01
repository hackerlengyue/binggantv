package subtitle

import (
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

// LiveCueIndex is an immutable index for the subtitle text visible at a
// playback position. It is built once per track and read from the render loop.
//
// Cues are active from Start up to, but excluding, End, matching CueAt. A
// render loop may read the index concurrently; it is never mutated after
// construction.
//
// Timings are positions in the subtitle timeline. ActiveText and
// NextChangeAfter apply the subtitle delay themselves: they query the index at
// pos + offsetMs milliseconds.
//
// Lookup never scans the whole track: it binary-searches the sorted start
// times, then uses a prefix maximum of cue ends to locate the first cue that
// can still be active when the track has overlapping or long-running cues.
type LiveCueIndex struct {
	starts  []time.Duration // cue Start, non-decreasing
	ends    []time.Duration // cue End, parallel to starts
	maxEnd  []time.Duration // maxEnd[i] = max(ends[:i+1])
	lineOff []int           // cue i owns lines[lineOff[i]:lineOff[i+1]]
	lines   []string        // non-empty display lines, surrounding space trimmed
}

// liveMaxDedupLines is how many distinct lines ActiveText tracks on the stack
// while removing duplicates. A subtitle frame shows a handful of lines; when
// there are more, the slice spills to the heap and the result stays correct.
const liveMaxDedupLines = 8

// liveMaxChangeScan bounds NextChangeAfter's search for a visible text change.
// It only matters for pathological tracks where many overlapping cues repeat
// the same text.
const liveMaxChangeScan = 64

// NewLiveCueIndex builds an index over cues without changing or retaining the
// caller's slice. Cues that can never display are skipped:
// End <= Start, or text that is empty after blank lines are trimmed.
func NewLiveCueIndex(cues []Cue) *LiveCueIndex {
	idx := &LiveCueIndex{lineOff: []int{0}}
	if len(cues) == 0 {
		return idx
	}

	if !cuesSortedByStart(cues) {
		cues = sortCues(slices.Clone(cues))
	}

	idx.starts = make([]time.Duration, 0, len(cues))
	idx.ends = make([]time.Duration, 0, len(cues))
	idx.maxEnd = make([]time.Duration, 0, len(cues))
	idx.lineOff = make([]int, 1, len(cues)+1)
	for _, cue := range cues {
		if cue.End <= cue.Start {
			continue
		}
		before := len(idx.lines)
		idx.lines = appendLiveCueLines(idx.lines, cue.Text)
		if len(idx.lines) == before {
			continue
		}
		idx.starts = append(idx.starts, cue.Start)
		idx.ends = append(idx.ends, cue.End)
		prefixEnd := cue.End
		if n := len(idx.maxEnd); n > 0 && idx.maxEnd[n-1] > prefixEnd {
			prefixEnd = idx.maxEnd[n-1]
		}
		idx.maxEnd = append(idx.maxEnd, prefixEnd)
		idx.lineOff = append(idx.lineOff, len(idx.lines))
	}
	return idx
}

// Len reports how many cues can be displayed. Cues skipped by NewLiveCueIndex
// are not counted.
func (idx *LiveCueIndex) Len() int {
	if idx == nil {
		return 0
	}
	return len(idx.starts)
}

// ActiveText returns the subtitle text visible at pos + offsetMs milliseconds,
// or "" when nothing is showing. Only Cue.Text is rendered; Translated is
// ignored.
//
// Overlapping cues are emitted in start-time order (input order for equal
// starts), each cue's lines keep their order, blank lines are dropped, and
// identical lines are shown once. Lines are joined with "\n".
//
// The lookup is O(log N + k) for k candidate cues. The hot path takes no
// locks and, for the usual one-line cue, allocates nothing at all; otherwise
// it allocates only the returned string.
func (idx *LiveCueIndex) ActiveText(pos time.Duration, offsetMs int) string {
	if idx == nil || len(idx.starts) == 0 {
		return ""
	}
	return idx.textAt(saturatingAddDuration(pos, offsetMillis(offsetMs)))
}

// NextChangeAfter returns the earliest position after pos at which
// ActiveText, evaluated with the same offsetMs, would return different text. A
// render loop can therefore hold the current overlay until then. It returns
// false when the text will never change again.
//
// A cue boundary alone does not count: if a cue ends while an overlapping cue
// keeps every visible line on screen, the boundary is skipped. The scan is
// bounded (liveMaxChangeScan); in the rare case of many consecutive
// text-preserving boundaries the returned instant is still no later than the
// real change, so the caller simply asks again.
func (idx *LiveCueIndex) NextChangeAfter(pos time.Duration, offsetMs int) (time.Duration, bool) {
	if idx == nil || len(idx.starts) == 0 {
		return 0, false
	}
	off := offsetMillis(offsetMs)
	t := saturatingAddDuration(pos, off)
	text := idx.textAt(t)
	for scanned := 0; ; scanned++ {
		event, ok := idx.nextEventAfter(t)
		if !ok {
			return 0, false
		}
		nextText := idx.textAt(event)
		if nextText != text || scanned >= liveMaxChangeScan {
			at := saturatingSubDuration(event, off)
			if at <= pos || saturatingAddDuration(at, off) != event {
				// This boundary lies outside the representable playback timeline.
				return 0, false
			}
			return at, true
		}
		t, text = event, nextText
	}
}

// textAt is ActiveText for an already offset-adjusted timeline position.
func (idx *LiveCueIndex) textAt(t time.Duration) string {
	lo, hi := idx.activeRange(t)
	if lo >= hi {
		return ""
	}
	// A single active cue with one line is the common case; its line is
	// already normalized, so return it as-is.
	if hi-lo == 1 {
		lines := idx.lines[idx.lineOff[lo]:idx.lineOff[lo+1]]
		if len(lines) == 1 {
			return lines[0]
		}
	}

	// Size the builder up front so producing the returned string takes a
	// single allocation.
	size := 0
	for i := lo; i < hi; i++ {
		if idx.ends[i] <= t {
			continue
		}
		for _, line := range idx.lines[idx.lineOff[i]:idx.lineOff[i+1]] {
			size += len(line) + 1
		}
	}
	var b strings.Builder
	b.Grow(size)

	var inline [liveMaxDedupLines]string
	seen := inline[:0]
	for i := lo; i < hi; i++ {
		if idx.ends[i] <= t {
			continue
		}
		for _, line := range idx.lines[idx.lineOff[i]:idx.lineOff[i+1]] {
			duplicate := false
			for _, earlier := range seen {
				if earlier == line {
					duplicate = true
					break
				}
			}
			if duplicate {
				continue
			}
			seen = append(seen, line)
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(line)
		}
	}
	return b.String()
}

// activeRange returns the half-open index range [lo, hi) containing every cue
// that can be active at t. Cues from hi on start after t. Cues before lo ended
// at or before t because maxEnd is a prefix maximum. The range can still hold
// ended cues between lo and hi; callers check ends[i] > t.
func (idx *LiveCueIndex) activeRange(t time.Duration) (lo, hi int) {
	hi = sort.Search(len(idx.starts), func(i int) bool { return idx.starts[i] > t })
	switch {
	case hi == 0 || idx.maxEnd[hi-1] <= t:
		return hi, hi
	case hi == 1 || idx.maxEnd[hi-2] <= t:
		return hi - 1, hi
	}
	lo = sort.Search(hi-1, func(i int) bool { return idx.maxEnd[i] > t })
	return lo, hi
}

// nextEventAfter returns the earliest cue boundary strictly after t. Every
// active cue contributes its end; the earliest cue that has not started
// contributes its start. No later cue can begin before starts[hi], and ends
// always follow their own starts, so these are the only candidates.
func (idx *LiveCueIndex) nextEventAfter(t time.Duration) (time.Duration, bool) {
	lo, hi := idx.activeRange(t)
	event := time.Duration(0)
	found := false
	if hi < len(idx.starts) {
		event = idx.starts[hi]
		found = true
	}
	for i := lo; i < hi; i++ {
		if idx.ends[i] > t && (!found || idx.ends[i] < event) {
			event = idx.ends[i]
			found = true
		}
	}
	return event, found
}

// appendLiveCueLines appends display lines, trimming surrounding space
// and dropping blank lines. Trailing "\r" from CRLF input is trimmed as well.
func appendLiveCueLines(lines []string, text string) []string {
	for raw := range strings.Lines(text) {
		if line := strings.TrimSpace(raw); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// offsetMillis converts a millisecond subtitle delay to a Duration, clamping
// instead of wrapping for values that cannot be represented.
func offsetMillis(offsetMs int) time.Duration {
	ms := int64(offsetMs)
	if ms > math.MaxInt64/int64(time.Millisecond) {
		return time.Duration(math.MaxInt64)
	}
	if ms < math.MinInt64/int64(time.Millisecond) {
		return time.Duration(math.MinInt64)
	}
	return time.Duration(ms) * time.Millisecond
}

// saturatingAddDuration adds b to a, clamping on overflow.
func saturatingAddDuration(a, b time.Duration) time.Duration {
	sum := a + b
	if b > 0 && sum < a {
		return time.Duration(math.MaxInt64)
	}
	if b < 0 && sum > a {
		return time.Duration(math.MinInt64)
	}
	return sum
}

// saturatingSubDuration subtracts b from a, clamping on overflow.
func saturatingSubDuration(a, b time.Duration) time.Duration {
	diff := a - b
	if b < 0 && diff < a {
		return time.Duration(math.MaxInt64)
	}
	if b > 0 && diff > a {
		return time.Duration(math.MinInt64)
	}
	return diff
}
