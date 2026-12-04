package subtitle

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

func TestPropSortedCueIndexOracle(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x50b7171e, 0xc0e1d3))

	linearActiveIndices := func(cues []Cue, pos time.Duration) []int {
		var out []int
		for i, c := range cues {
			if c.Start <= pos && pos < c.End {
				out = append(out, i)
			}
		}
		return out
	}

	const trials = 400
	var reusedDst []int

	for trial := range trials {
		var cues []Cue
		includeZeroLen := false

		switch trial % 8 {
		case 0:
			// Empty or singleton
			if trial%16 == 0 {
				cues = nil
			} else {
				st := time.Duration(rng.IntN(20)) * time.Millisecond
				dur := time.Duration(rng.IntN(20)) * time.Millisecond
				if dur == 0 {
					includeZeroLen = true
				}
				cues = []Cue{{Start: st, End: st + dur, Text: "only"}}
			}
		case 1:
			// Strictly positive overlapping + nested + duplicate starts
			n := 1 + rng.IntN(64)
			cues = make([]Cue, n)
			for i := range n {
				st := time.Duration(rng.IntN(40)) * time.Millisecond
				dur := time.Duration(1+rng.IntN(30)) * time.Millisecond
				cues[i] = Cue{Start: st, End: st + dur, Text: fmt.Sprintf("c%d", i)}
			}
		case 2:
			// Adjacent touching intervals [a, b), [b, c), ... with occasional overlaps
			n := 2 + rng.IntN(50)
			cues = make([]Cue, n)
			cur := time.Duration(rng.IntN(10)) * time.Millisecond
			for i := range n {
				dur := time.Duration(1+rng.IntN(15)) * time.Millisecond
				cues[i] = Cue{Start: cur, End: cur + dur, Text: fmt.Sprintf("adj%d", i)}
				if rng.IntN(4) == 0 {
					// Backtrack slightly for overlap
					cur = max(0, cur-time.Duration(rng.IntN(5))*time.Millisecond)
				} else {
					cur += dur
				}
			}
		case 3:
			// Long spanning banner + many short expired/active cues
			n := 4 + rng.IntN(70)
			cues = make([]Cue, n)
			cues[0] = Cue{Start: 0, End: 500 * time.Millisecond, Text: "banner"}
			for i := 1; i < n; i++ {
				st := time.Duration(rng.IntN(450)) * time.Millisecond
				dur := time.Duration(1+rng.IntN(25)) * time.Millisecond
				cues[i] = Cue{Start: st, End: st + dur, Text: fmt.Sprintf("short%d", i)}
			}
		case 4:
			// Power-of-two exact sizes (1, 2, 4, 8, 16, 32, 64) and +/-1 boundary sizes
			sizes := []int{1, 2, 3, 4, 5, 7, 8, 9, 15, 16, 17, 31, 32, 33, 63, 64}
			n := sizes[rng.IntN(len(sizes))]
			cues = make([]Cue, n)
			for i := range n {
				st := time.Duration(rng.IntN(60)) * time.Millisecond
				dur := time.Duration(1+rng.IntN(20)) * time.Millisecond
				cues[i] = Cue{Start: st, End: st + dur, Text: fmt.Sprintf("p%d", i)}
			}
		case 5:
			// All identical Start, varying End (including duplicates)
			n := 2 + rng.IntN(30)
			cues = make([]Cue, n)
			base := time.Duration(rng.IntN(20)) * time.Millisecond
			for i := range n {
				dur := time.Duration(1+rng.IntN(25)) * time.Millisecond
				cues[i] = Cue{Start: base, End: base + dur, Text: fmt.Sprintf("same%d", i)}
			}
		case 6:
			// Mixed zero-length and positive-length cues
			includeZeroLen = true
			n := 2 + rng.IntN(50)
			cues = make([]Cue, n)
			for i := range n {
				st := time.Duration(rng.IntN(40)) * time.Millisecond
				var dur time.Duration
				if rng.IntN(3) == 0 {
					dur = 0
				} else {
					dur = time.Duration(1+rng.IntN(20)) * time.Millisecond
				}
				cues[i] = Cue{Start: st, End: st + dur, Text: fmt.Sprintf("mix%d", i)}
			}
		case 7:
			// All zero-length cues
			includeZeroLen = true
			n := 1 + rng.IntN(25)
			cues = make([]Cue, n)
			for i := range n {
				st := time.Duration(rng.IntN(30)) * time.Millisecond
				cues[i] = Cue{Start: st, End: st, Text: fmt.Sprintf("zero%d", i)}
			}
		}

		cues = sortCues(cues)
		idx := NewSortedCueIndex(cues)

		// Collect interesting query positions: boundaries +/- 1ns and random points.
		maxT := time.Duration(0)
		queries := make([]time.Duration, 0, len(cues)*4+20)
		queries = append(queries, -10*time.Millisecond, -1, 0, 1)
		for _, c := range cues {
			if c.End > maxT {
				maxT = c.End
			}
			if c.Start > maxT {
				maxT = c.Start
			}
			queries = append(queries, c.Start-1, c.Start, c.Start+1, c.End-1, c.End, c.End+1)
		}
		queries = append(queries, maxT+time.Millisecond, maxT+time.Second)
		for range 16 {
			queries = append(queries, time.Duration(rng.IntN(int(maxT/time.Millisecond)+20))*time.Millisecond)
		}

		for _, pos := range queries {
			wantIdx := linearActiveIndices(cues, pos)
			gotAll := idx.AllAt(pos)
			wantSorted := CuesAtSorted(cues, pos)

			if len(gotAll) != len(wantIdx) || len(wantSorted) != len(wantIdx) {
				t.Fatalf("trial %d pos=%v: AllAt len=%d CuesAtSorted len=%d want=%d",
					trial, pos, len(gotAll), len(wantSorted), len(wantIdx))
			}
			for j, ci := range wantIdx {
				if gotAll[j] != &cues[ci] {
					t.Fatalf("trial %d pos=%v: AllAt[%d] pointer mismatch (want &cues[%d])", trial, pos, j, ci)
				}
				if wantSorted[j] != &cues[ci] {
					t.Fatalf("trial %d pos=%v: CuesAtSorted[%d] pointer mismatch (want &cues[%d])", trial, pos, j, ci)
				}
			}

			// Single-cue At parity with CueAtSorted.
			if gotAt, wantAt := idx.At(pos), CueAtSorted(cues, pos); gotAt != wantAt {
				t.Fatalf("trial %d pos=%v: At=%p != CueAtSorted=%p", trial, pos, gotAt, wantAt)
			}

			// ActiveIndices + nextChange invariants (also exercise reused dst slice).
			gotIdx, nextChange, hasNext := idx.ActiveIndices(pos, reusedDst[:0])
			reusedDst = gotIdx
			if !slices.Equal(gotIdx, wantIdx) {
				t.Fatalf("trial %d pos=%v: ActiveIndices=%v want=%v", trial, pos, gotIdx, wantIdx)
			}

			if !hasNext {
				// No future change: active set must remain empty for every position > pos.
				if len(wantIdx) != 0 {
					t.Fatalf("trial %d pos=%v: hasNext=false while active=%v", trial, pos, wantIdx)
				}
				for _, probe := range []time.Duration{pos + 1, maxT, maxT + 1} {
					if probe > pos {
						if later := linearActiveIndices(cues, probe); len(later) != 0 {
							t.Fatalf("trial %d pos=%v: hasNext=false but active(%v)=%v", trial, pos, probe, later)
						}
					}
				}
				continue
			}

			// Strict forward progress so stepping pos = nextChange always terminates.
			if nextChange <= pos {
				t.Fatalf("trial %d pos=%v: nextChange=%v <= pos", trial, pos, nextChange)
			}

			// Active set MUST be constant across [pos, nextChange).
			probes := []time.Duration{pos, nextChange - 1}
			if mid := pos + (nextChange-pos)/2; mid > pos && mid < nextChange {
				probes = append(probes, mid)
			}
			for _, probe := range probes {
				if probe < pos || probe >= nextChange {
					continue
				}
				atProbe := linearActiveIndices(cues, probe)
				if !slices.Equal(atProbe, wantIdx) {
					t.Fatalf("trial %d pos=%v nextChange=%v: active set changed inside [pos,nextChange) at %v: got=%v want=%v",
						trial, pos, nextChange, probe, atProbe, wantIdx)
				}
			}

			// For positive-length cue sets (all Start < End), active set MUST strictly change at nextChange.
			atNext := linearActiveIndices(cues, nextChange)
			if !includeZeroLen {
				if slices.Equal(atNext, wantIdx) {
					t.Fatalf("trial %d pos=%v nextChange=%v: active set did NOT change at nextChange (still %v)",
						trial, pos, nextChange, atNext)
				}
			}
		}

		// Verify stepping pos = nextChange from before first cue terminates cleanly in bounded steps.
		cur := time.Duration(-1)
		steps := 0
		maxSteps := 2*len(cues) + 2
		for {
			_, next, ok := idx.ActiveIndices(cur, nil)
			if !ok {
				break
			}
			if next <= cur {
				t.Fatalf("trial %d step walk stalled: cur=%v next=%v", trial, cur, next)
			}
			cur = next
			steps++
			if steps > maxSteps {
				t.Fatalf("trial %d step walk exceeded bound %d", trial, maxSteps)
			}
		}
	}
}

func assertValidCueInvariants(t *testing.T, label string, cues []Cue) {
	t.Helper()
	for i, c := range cues {
		if c.Start < 0 {
			t.Fatalf("%s: cue[%d].Start = %v < 0", label, i, c.Start)
		}
		if c.End <= c.Start {
			t.Fatalf("%s: cue[%d] has End=%v <= Start=%v", label, i, c.End, c.Start)
		}
		if i > 0 && cues[i].Start < cues[i-1].Start {
			t.Fatalf("%s: cues not sorted at %d: prev=%v > cur=%v", label, i, cues[i-1].Start, cues[i].Start)
		}
	}
}

func TestPropSubtitleParsersInvariants(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x50b1234, 0x987654))

	randTS := func(sep string) string {
		h := rng.IntN(12)
		m := rng.IntN(65) // intentionally include occasional invalid >=60
		s := rng.IntN(65)
		ms := rng.IntN(1000)
		if rng.IntN(12) == 0 {
			return fmt.Sprintf("-%02d:%02d:%02d%s%03d", h, m, s, sep, ms)
		}
		return fmt.Sprintf("%02d:%02d:%02d%s%03d", h, m, s, sep, ms)
	}

	randASSTS := func() string {
		h := rng.IntN(10)
		m := rng.IntN(65)
		s := rng.IntN(65)
		cs := rng.IntN(100)
		return fmt.Sprintf("%d:%02d:%02d.%02d", h, m, s, cs)
	}

	const trials = 300
	for trial := range trials {
		var raw []byte
		switch trial % 5 {
		case 0: // Random SRT
			var sb strings.Builder
			n := 1 + rng.IntN(12)
			for i := range n {
				fmt.Fprintf(&sb, "%d\n%s --> %s\nLine %d %s\n\n",
					i+1, randTS(","), randTS(","), i, strings.Repeat("x", rng.IntN(20)))
			}
			raw = []byte(sb.String())
		case 1: // Random WebVTT
			var sb strings.Builder
			sb.WriteString("WEBVTT\n\n")
			n := 1 + rng.IntN(12)
			for i := range n {
				fmt.Fprintf(&sb, "%s --> %s\n<b>Cue %d</b>\n\n", randTS("."), randTS("."), i)
			}
			raw = []byte(sb.String())
		case 2: // Random ASS/SSA with shuffled Format columns and tags
			var sb strings.Builder
			sb.WriteString("[Script Info]\nTitle: Prop\n\n[Events]\n")
			if rng.IntN(2) == 0 {
				sb.WriteString("Format: Layer, Start, End, Style, Text\n")
			} else {
				sb.WriteString("Format: Start, Text, End, Style\n")
			}
			n := 1 + rng.IntN(12)
			for i := range n {
				if rng.IntN(2) == 0 {
					fmt.Fprintf(&sb, "Dialogue: 0,%s,%s,Default,{\\b1}Line %d\\NPart 2\n", randASSTS(), randASSTS(), i)
				} else {
					fmt.Fprintf(&sb, "Dialogue: %s,Text %d,%s,Default\n", randASSTS(), i, randASSTS())
				}
			}
			raw = []byte(sb.String())
		case 3: // UTF-16LE / UTF-16BE encoded SRT
			s := fmt.Sprintf("1\n%s --> %s\nHello UTF16 %d\n", randTS(","), randTS(","), trial)
			u16 := utf16.Encode([]rune(s))
			if rng.IntN(2) == 0 {
				raw = []byte{0xFF, 0xFE}
				for _, r := range u16 {
					raw = append(raw, byte(r), byte(r>>8))
				}
			} else {
				raw = []byte{0xFE, 0xFF}
				for _, r := range u16 {
					raw = append(raw, byte(r>>8), byte(r))
				}
			}
		case 4: // Random adversarial bytes / NULs / truncated fragments
			n := rng.IntN(256)
			raw = make([]byte, n)
			for i := range raw {
				raw[i] = byte(rng.IntN(256))
			}
		}

		assertValidCueInvariants(t, fmt.Sprintf("ParseAutoBytes#%d", trial), ParseAutoBytes(raw))
		s := string(raw)
		assertValidCueInvariants(t, fmt.Sprintf("ParseSRT#%d", trial), ParseSRT(s))
		assertValidCueInvariants(t, fmt.Sprintf("ParseWebVTT#%d", trial), ParseWebVTT(s))
		assertValidCueInvariants(t, fmt.Sprintf("ParseASS#%d", trial), ParseASS(s))
	}
}

func FuzzParseAutoBytes(f *testing.F) {
	f.Add([]byte("1\n00:00:01,000 --> 00:00:03,500\nHello world\n\n2\n00:00:02,000 --> 00:00:04,000\nOverlap\n"))
	f.Add([]byte("WEBVTT\n\n00:01.000 --> 00:02.500\n<c>WebVTT cue</c>\n"))
	f.Add([]byte("[Events]\nFormat: Start, End, Text\nDialogue: 0:00:05.00,0:00:02.00,Reversed\nDialogue: 0:00:02.00,0:00:02.00,Zero\nDialogue: 0:00:01.00,0:00:03.00,{\\p1}m 0 0{\\p0}Hi\n"))
	f.Add([]byte("\xef\xbb\xbf1\r\n00:00:00,000 --> 00:00:01,000\r\nBOM\r\n"))
	f.Add([]byte{0xFF, 0xFE, '1', 0, '\n', 0, '0', 0, '0', 0, ':', 0, '0', 0, '0', 0, ':', 0, '0', 0, '1', 0, ',', 0, '0', 0, '0', 0, '0', 0, ' ', 0, '-', 0, '-', 0, '>', 0, ' ', 0, '0', 0, '0', 0, ':', 0, '0', 0, '0', 0, ':', 0, '0', 0, '2', 0, ',', 0, '0', 0, '0', 0, '0', 0, '\n', 0, 'X', 0})
	f.Add([]byte("1\n-00:00:01,000 --> 00:00:02,000\nNeg\n"))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64*1024 {
			data = data[:64*1024]
		}
		assertValidCueInvariants(t, "ParseAutoBytes", ParseAutoBytes(data))
		s := string(data)
		assertValidCueInvariants(t, "ParseSRT", ParseSRT(s))
		assertValidCueInvariants(t, "ParseWebVTT", ParseWebVTT(s))
		assertValidCueInvariants(t, "ParseASS", ParseASS(s))
	})
}

func TestPropASRFiniteAndPlaybackSpeedInvariants(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xa57f1017, 0x5feed))

	localInputs := []string{
		"/tmp/movie.mp4",
		"/Users/test/video with spaces.mkv",
		"file:///tmp/clip.ts",
		"FILE:///var/media/vod.m3u8",
		`C:\Videos\episode.mp4`,
		`d:/media/clip.mkv`,
		`\\nas\share\film.mp4`,
		"relative/clip.mp4",
		"./local.ts",
	}
	netSchemes := []string{"http", "https", "rtsp", "rtmp", "udp", "mms"}

	for i := range 200 {
		if i < len(localInputs) {
			u := localInputs[i]
			if !IsLocalASRInput(u) {
				t.Fatalf("IsLocalASRInput(%q) = false, want true", u)
			}
			if !IsFiniteASRInput(u, false) || !IsFiniteASRInput(u, true) {
				t.Fatalf("IsFiniteASRInput(%q, *) must always be true for local input", u)
			}
			s := NewLiveASRSession(LiveASRConfig{StreamURL: u, IsFinite: false}, nil)
			if !s.IsFinite() {
				t.Fatalf("LiveASRSession(%q, isFinite=false).IsFinite() = false", u)
			}
			continue
		}
		scheme := netSchemes[rng.IntN(len(netSchemes))]
		u := fmt.Sprintf("%s://stream%d.example.test/live/%d.m3u8", scheme, i, rng.IntN(1000))
		if IsLocalASRInput(u) {
			t.Fatalf("IsLocalASRInput(%q) = true, want false", u)
		}
		if IsFiniteASRInput(u, false) {
			t.Fatalf("IsFiniteASRInput(%q, false) = true, want false", u)
		}
		if !IsFiniteASRInput(u, true) {
			t.Fatalf("IsFiniteASRInput(%q, true) = false, want true", u)
		}
		for _, finiteFlag := range []bool{false, true} {
			sess := NewLiveASRSession(LiveASRConfig{
				StreamURL:    u,
				IsFinite:     finiteFlag,
				PlaybackRate: 2.0,
			}, nil)
			if sess.IsFinite() != finiteFlag {
				t.Fatalf("session.IsFinite() = %v, want %v for %q", sess.IsFinite(), finiteFlag, u)
			}
			if scheme == "http" || scheme == "https" {
				args, err := sess.AudioCaptureArgs()
				if err != nil {
					t.Fatalf("AudioCaptureArgs(%q): %v", u, err)
				}
				hasPacing := slices.Contains(args, "-readrate") || slices.Contains(args, "-re")
				if !finiteFlag && hasPacing {
					t.Fatalf("non-finite session emitted pacing flags: %q", args)
				}
				if finiteFlag && !slices.Contains(args, "-readrate") {
					t.Fatalf("finite session with rate=2.0 missing -readrate: %q", args)
				}
			}
		}
	}

	// Playback speed clamping invariants across edge and random floats.
	edgeRates := []float64{
		math.NaN(), math.Inf(1), math.Inf(-1),
		math.Copysign(0, -1), 0, -1e-9, -0.25, -1, -100,
		math.SmallestNonzeroFloat64, 1e-6, 0.1, 0.2499999, 0.25,
		0.5, 0.75, 1.0, 1.25, 1.5, 2.0, 3.999999, 4.0,
		4.000001, 8.0, 1000.0, math.MaxFloat64,
	}
	positiveSamples := make([]float64, 0, 320)
	for _, r := range edgeRates {
		got := sanitizeASRPlaybackRate(r)
		if math.IsNaN(got) || math.IsInf(got, 0) || got < 0.25 || got > 4.0 {
			t.Fatalf("sanitizeASRPlaybackRate(%v) = %v outside [0.25, 4.0]", r, got)
		}
		if math.IsNaN(r) || math.IsInf(r, 0) || r <= 0 {
			if got != 1.0 {
				t.Fatalf("sanitizeASRPlaybackRate(%v) = %v, want 1.0", r, got)
			}
		} else {
			positiveSamples = append(positiveSamples, r)
		}
		// Idempotence
		if again := sanitizeASRPlaybackRate(got); again != got {
			t.Fatalf("sanitizeASRPlaybackRate not idempotent: f(%v)=%v, f(f)=%v", r, got, again)
		}
		// LiveASRSession.PlaybackRate agrees with sanitizeASRPlaybackRate
		sess := NewLiveASRSession(LiveASRConfig{StreamURL: "https://example.test/v.m3u8", IsFinite: true, PlaybackRate: r}, nil)
		if sess.PlaybackRate() != got {
			t.Fatalf("LiveASRSession.PlaybackRate(%v) = %v, want %v", r, sess.PlaybackRate(), got)
		}
	}

	for range 300 {
		// Log-uniform random floats across huge range, positive and negative.
		exp := rng.Float64()*20 - 10 // [-10, +10]
		r := math.Pow(10, exp)
		if rng.IntN(4) == 0 {
			r = -r
		}
		got := sanitizeASRPlaybackRate(r)
		if math.IsNaN(got) || math.IsInf(got, 0) || got < 0.25 || got > 4.0 {
			t.Fatalf("sanitizeASRPlaybackRate(%v) = %v outside [0.25, 4.0]", r, got)
		}
		if r <= 0 && got != 1.0 {
			t.Fatalf("sanitizeASRPlaybackRate(%v) = %v, want 1.0", r, got)
		}
		if r >= 0.25 && r <= 4.0 && got != r {
			t.Fatalf("sanitizeASRPlaybackRate(%v) = %v, want identity", r, got)
		}
		if sanitizeASRPlaybackRate(got) != got {
			t.Fatalf("sanitizeASRPlaybackRate not idempotent for %v", r)
		}
		if r > 0 {
			positiveSamples = append(positiveSamples, r)
		}
	}

	// Monotonicity on (0, +Inf): a <= b => sanitize(a) <= sanitize(b).
	slices.Sort(positiveSamples)
	for i := 1; i < len(positiveSamples); i++ {
		prev := sanitizeASRPlaybackRate(positiveSamples[i-1])
		cur := sanitizeASRPlaybackRate(positiveSamples[i])
		if cur < prev {
			t.Fatalf("monotonicity violated: f(%v)=%v > f(%v)=%v",
				positiveSamples[i-1], prev, positiveSamples[i], cur)
		}
	}
}
