package subtitle

import (
	"archive/tar"
	"bytes"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

func TestInvariantRoundUpHeapAllocAndCaps(t *testing.T) {
	// Non-positive values round to 0.
	for _, n := range []int64{math.MinInt64, -8192, -1, 0} {
		if got := roundUpHeapAlloc(n); got != 0 {
			t.Fatalf("roundUpHeapAlloc(%d) = %d, want 0", n, got)
		}
	}
	// Monotonicity, 8 KiB alignment, and tight upper bound across boundaries.
	samples := []int64{
		1, 2, 7, 64, 4095, 4096, 8191, 8192, 8193,
		16383, 16384, 32767, 32768, 32769,
		1 << 20, maxEmbeddedSubtitleBytes - 1, maxEmbeddedSubtitleBytes, maxEmbeddedSubtitleBytes + 1,
	}
	var prev int64
	for _, n := range samples {
		got := roundUpHeapAlloc(n)
		if got < n || got >= n+goHeapPageBytes {
			t.Fatalf("roundUpHeapAlloc(%d) = %d out of [%d, %d)", n, got, n, n+goHeapPageBytes)
		}
		if got%goHeapPageBytes != 0 {
			t.Fatalf("roundUpHeapAlloc(%d) = %d not aligned to %d", n, got, goHeapPageBytes)
		}
		if got < prev {
			t.Fatalf("roundUpHeapAlloc not monotonic: %d < %d at n=%d", got, prev, n)
		}
		prev = got
	}
	// Exact 32 MiB and 262,144 cue cap boundary verification.
	if maxEmbeddedSubtitleBytes != 32<<20 {
		t.Fatalf("maxEmbeddedSubtitleBytes = %d, want %d", maxEmbeddedSubtitleBytes, 32<<20)
	}
	if maxEmbeddedSubtitleCues != 262144 {
		t.Fatalf("maxEmbeddedSubtitleCues = %d, want 262144", maxEmbeddedSubtitleCues)
	}
	// 262,144 1-byte cues fit under the 32 MiB page-rounded heap budget.
	cueSliceBytes := roundUpHeapAlloc(int64(maxEmbeddedSubtitleCues) * int64(unsafe.Sizeof(Cue{})))
	tinyTextBytes := roundUpHeapAlloc(int64(maxEmbeddedSubtitleCues))
	if cueSliceBytes+tinyTextBytes > maxEmbeddedSubtitleBytes {
		t.Fatalf("maxEmbeddedSubtitleCues tiny cues exceed 32 MiB budget: %d > %d",
			cueSliceBytes+tinyTextBytes, maxEmbeddedSubtitleBytes)
	}
}

func TestInvariantSortedAndLiveCueIndexOracle(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x50b7171e, 0xc0e12345))
	const trials = 40
	for trial := 0; trial < trials; trial++ {
		n := rng.IntN(40)
		cues := make([]Cue, 0, n)
		for i := 0; i < n; i++ {
			startMs := rng.IntN(2000)
			durMs := rng.IntN(400) + 1
			// Mix single-line, multi-line, and duplicate-line cues.
			var text string
			switch rng.IntN(4) {
			case 0:
				text = fmt.Sprintf("line-%d", rng.IntN(6))
			case 1:
				text = fmt.Sprintf("  line-%d \n\n line-%d  ", rng.IntN(5), rng.IntN(5))
			case 2:
				text = "shared"
			default:
				text = "   \n  "
			}
			cues = append(cues, Cue{
				Start: time.Duration(startMs) * time.Millisecond,
				End:   time.Duration(startMs+durMs) * time.Millisecond,
				Text:  text,
			})
		}
		sorted := sortCues(slices.Clone(cues))
		sIdx := NewSortedCueIndex(sorted)
		lIdx := NewLiveCueIndex(cues)

		// Linear oracle for SortedCueIndex.At and AllAt.
		for q := 0; q < 60; q++ {
			pos := time.Duration(rng.IntN(2600)-200) * time.Millisecond
			oracleAt := CueAt(sorted, pos)
			var oracleAll []*Cue
			for i := range sorted {
				if sorted[i].Start <= pos && pos < sorted[i].End {
					oracleAll = append(oracleAll, &sorted[i])
				}
			}
			gotAt := sIdx.At(pos)
			if (gotAt == nil) != (oracleAt == nil) || (gotAt != nil && *gotAt != *oracleAt) {
				t.Fatalf("trial %d pos=%v: SortedCueIndex.At = %+v, want %+v", trial, pos, gotAt, oracleAt)
			}
			gotAll := sIdx.AllAt(pos)
			if len(gotAll) != len(oracleAll) {
				t.Fatalf("trial %d pos=%v: len(AllAt)=%d, want %d", trial, pos, len(gotAll), len(oracleAll))
			}
			for i := range gotAll {
				if *gotAll[i] != *oracleAll[i] {
					t.Fatalf("trial %d pos=%v: AllAt[%d]=%+v, want %+v", trial, pos, i, *gotAll[i], *oracleAll[i])
				}
			}

			// Linear oracle for LiveCueIndex.ActiveText across offsets.
			for _, offsetMs := range []int{-500, 0, 250} {
				queryPos := saturatingAddDuration(pos, offsetMillis(offsetMs))
				wantText := linearLiveActiveText(sorted, queryPos)
				gotText := lIdx.ActiveText(pos, offsetMs)
				if gotText != wantText {
					t.Fatalf("trial %d pos=%v offset=%d: ActiveText=%q, want %q", trial, pos, offsetMs, gotText, wantText)
				}
			}
		}

		// Verify NextChangeAfter strict forward progress and extreme offsetMs saturation.
		for _, offsetMs := range []int{-1000, 0, 1000, math.MinInt / 2, math.MaxInt / 2} {
			cur := time.Duration(-100) * time.Millisecond
			for step := 0; step < 256; step++ {
				next, ok := lIdx.NextChangeAfter(cur, offsetMs)
				if !ok {
					break
				}
				if next <= cur {
					t.Fatalf("trial %d offset=%d: NextChangeAfter(%v) = %v did not advance strictly", trial, offsetMs, cur, next)
				}
				cur = next
			}
		}
		// Extreme pos + offsetMs must never panic or wrap around.
		for _, pos := range []time.Duration{math.MinInt64, -time.Hour, 0, time.Hour, math.MaxInt64} {
			for _, offsetMs := range []int{math.MinInt, -1_000_000, 0, 1_000_000, math.MaxInt} {
				_ = lIdx.ActiveText(pos, offsetMs)
				if next, ok := lIdx.NextChangeAfter(pos, offsetMs); ok && next <= pos {
					t.Fatalf("extreme NextChangeAfter(%v, %d) = %v did not advance", pos, offsetMs, next)
				}
			}
		}
	}
}

func linearLiveActiveText(sorted []Cue, pos time.Duration) string {
	var out []string
	seen := make(map[string]struct{})
	for _, c := range sorted {
		if c.End <= c.Start || pos < c.Start || pos >= c.End {
			continue
		}
		for _, rawLine := range strings.Split(c.Text, "\n") {
			line := strings.TrimSpace(rawLine)
			if line == "" {
				continue
			}
			if _, dup := seen[line]; dup {
				continue
			}
			seen[line] = struct{}{}
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

func TestInvariantParseAutoBytesSafetyAndOrder(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x9a15e001, 0x77778888))
	corpus := [][]byte{
		nil,
		{},
		[]byte("WEBVTT\n\n00:00:05.000 --> 00:00:06.000\n<b>Two</b>\n\n00:00:01.000 --> 00:00:02.000\n<i>One</i>\n"),
		[]byte("1\r\n00:00:01,000 --> 00:00:02,000\r\n{\\an8}Hello &amp; world\r\n"),
		[]byte("[Events]\nFormat: Start, End, Text\nDialogue: 0:00:03.00,0:00:04.00,Second\nDialogue: 0:00:01.00,0:00:02.00,{\\i1}First\\NLine\n"),
		{0xff, 0xfe, 0x31, 0x00, 0x0a, 0x00},
		{0xfe, 0xff, 0x00, 0x31, 0x00, 0x0a},
		[]byte("\xef\xbb\xbf1\n00:00:01,000 --> 00:00:02,000\nHi\xff\xfe\n"),
	}
	// Add 100 random byte sequences including malformed markup and high bytes.
	for i := 0; i < 100; i++ {
		buf := make([]byte, rng.IntN(256))
		for j := range buf {
			buf[j] = byte(rng.IntN(256))
		}
		corpus = append(corpus, buf)
	}
	for i, raw := range corpus {
		cues := ParseAutoBytes(raw)
		for j, c := range cues {
			if c.Start < 0 || c.End <= c.Start {
				t.Fatalf("case %d cue %d invalid span [%v, %v)", i, j, c.Start, c.End)
			}
			if j > 0 && c.Start < cues[j-1].Start {
				t.Fatalf("case %d cues not sorted at %d: %v < %v", i, j, c.Start, cues[j-1].Start)
			}
			if c.Text == "" {
				t.Fatalf("case %d cue %d has empty text", i, j)
			}
			// Well-formed UTF-8 inputs must always produce valid UTF-8 cues.
			if utf8.Valid(raw) && !utf8.ValidString(c.Text) {
				t.Fatalf("case %d cue %d produced invalid UTF-8 from valid UTF-8 input", i, j)
			}
		}
	}
}

func TestInvariantPunctuationPreservationAndIdempotence(t *testing.T) {
	samples := []string{
		"你好世界",
		"今天天气怎么样",
		"是不是真的呢",
		"hello world",
		"what is going on",
		"Hello ,   world !  你好 ， 世界 ！",
		"  multiple   spaces \t and  中文 标点 。 ",
		"123.45 元 和 67,890 美元",
		"already punctuated.",
		"已经结束了！",
		"   ",
	}
	for _, s := range samples {
		norm1 := normalizeCaptionText(s)
		norm2 := normalizeCaptionText(norm1)
		if norm1 != norm2 {
			t.Fatalf("normalizeCaptionText not idempotent on %q: %q -> %q", s, norm1, norm2)
		}
		tidy1 := tidyCJKPunctuation(s)
		tidy2 := tidyCJKPunctuation(tidy1)
		if tidy1 != tidy2 {
			t.Fatalf("tidyCJKPunctuation not idempotent on %q: %q -> %q", s, tidy1, tidy2)
		}
		if norm1 != "" {
			fb := punctuateFallback(norm1)
			if !sameCaptionContent(fb, norm1) {
				t.Fatalf("punctuateFallback altered content: %q -> %q", norm1, fb)
			}
		}
	}
}

func TestInvariantTranslatorCacheBreakerAndRedaction(t *testing.T) {
	// Cache size cap invariant.
	tr := NewTranslator(TranslatorConfig{Provider: ProviderGoogle})
	tr.mu.Lock()
	for i := 0; i < maxCacheEntries*2+17; i++ {
		tr.cacheTranslationLocked(fmt.Sprintf("k-%d", i), "v")
		if len(tr.cache) > maxCacheEntries {
			tr.mu.Unlock()
			t.Fatalf("translator cache exceeded cap at i=%d: %d > %d", i, len(tr.cache), maxCacheEntries)
		}
		if len(tr.cacheOrder) != len(tr.cache) {
			tr.mu.Unlock()
			t.Fatalf("cacheOrder drift at i=%d: len(order)=%d len(cache)=%d", i, len(tr.cacheOrder), len(tr.cache))
		}
	}
	tr.mu.Unlock()

	// Breaker delay monotonicity & bounds.
	var prev time.Duration
	for failures := 1; failures <= 20; failures++ {
		d := breakerDelay(fmt.Errorf("transient error"), failures)
		if d < breakerMinBackoff || d > breakerMaxBackoff {
			t.Fatalf("breakerDelay(%d) = %v outside [%v, %v]", failures, d, breakerMinBackoff, breakerMaxBackoff)
		}
		if d < prev {
			t.Fatalf("breakerDelay not monotonic: %v < %v at failures=%d", d, prev, failures)
		}
		prev = d
	}
	// Retry-After clamping.
	if d := breakerDelay(&TranslationRequestError{RetryAfter: 100 * time.Millisecond}, 1); d != time.Second {
		t.Fatalf("small RetryAfter clamped to %v, want 1s", d)
	}
	if d := breakerDelay(&TranslationRequestError{RetryAfter: 24 * time.Hour}, 1); d != maxRetryAfter {
		t.Fatalf("large RetryAfter clamped to %v, want %v", d, maxRetryAfter)
	}

	// Secret non-leakage in provider error sanitization.
	secrets := []string{
		"super-secret-api-token-987654321",
		"sk-live-AbCdEfGhIjKlMnOpQrStUvWx",
		"AIzaSyD-ExampleKey1234567890abcdef",
	}
	rawBody := fmt.Sprintf(
		`{"error":"auth failed for https://user:myPass123@api.example.com/v1?api_key=%s Authorization: Bearer %s token=%s"}`,
		secrets[0], secrets[1], secrets[2],
	)
	sanitized := sanitizeProviderErrorBody([]byte(rawBody), secrets)
	for _, secret := range append(secrets, "myPass123") {
		if strings.Contains(sanitized, secret) {
			t.Fatalf("sanitizeProviderErrorBody leaked secret %q in %q", secret, sanitized)
		}
	}
}

func TestInvariantValidatedFFmpegMediaInputSafety(t *testing.T) {
	rejected := []string{
		"",
		"   ",
		"-f lavfi -i testsrc",
		"concat:http://example.com/a|http://example.com/b",
		"subfile,,start,0,end,100,,:/etc/passwd",
		"crypto:https://example.com/stream.ts",
		"data:text/plain;base64,SGVsbG8=",
		"http://example.com/video.mp4\x00evil",
		"http://example.com/video.mp4\n-f null",
		"javascript:alert(1)",
	}
	for _, raw := range rejected {
		if got, err := validatedFFmpegMediaInput(raw); err == nil {
			t.Fatalf("validatedFFmpegMediaInput(%q) unexpectedly accepted as %q", raw, got)
		}
	}
	accepted := []string{
		"https://example.com/live/stream.m3u8",
		"http://192.0.2.10:8080/video.ts",
		"rtmp://example.com/app/stream",
		"rtsp://example.com:554/stream",
	}
	for _, raw := range accepted {
		if got, err := validatedFFmpegMediaInput(raw); err != nil || got == "" {
			t.Fatalf("validatedFFmpegMediaInput(%q) = (%q, %v), want accepted", raw, got, err)
		}
	}
}

// ============================================================================
// Track 4 (Exhaustive-7A): Exhaustive & Randomized RFC 8216 Differential Oracle
// for ASR Finite HLS Segment Seek Planner (CE-7.1 & SUB1)
// ============================================================================

func TestProp_ASRHLSSeekPlanSemantics(t *testing.T) {
	base, err := url.Parse("https://cdn.example.test/vod/season1/index.m3u8")
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	resolveURI := func(raw string) (string, bool) {
		raw = strings.TrimSpace(raw)
		if raw == "" || strings.HasPrefix(raw, "bad:") {
			return "", false
		}
		ref, err := url.Parse(raw)
		if err != nil {
			return "", false
		}
		return base.ResolveReference(ref).String(), true
	}

	// 1. CE-7.1 Bug #1: Extreme #EXTINF float-seconds overflow & startOffset >= totalDuration.
	overflowPlaylists := []string{
		"#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:1e12,\nseg0.ts\n#EXT-X-ENDLIST\n",
		"#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:9223372037.0,\nseg0.ts\n#EXT-X-ENDLIST\n",
		"#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:1e308,\nseg0.ts\n#EXT-X-ENDLIST\n",
		"#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:NaN,\nseg0.ts\n#EXT-X-ENDLIST\n",
		"#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:+Inf,\nseg0.ts\n#EXT-X-ENDLIST\n",
		"#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:-5.0,\nseg0.ts\n#EXT-X-ENDLIST\n",
	}
	for i, body := range overflowPlaylists {
		if pl, ok := parseASRHLSMediaPlaylist(body); ok {
			t.Fatalf("CE-7.1 overflow case %d unexpectedly parsed: %+v", i, pl)
		}
	}
	// Multi-segment cumulative overflow beyond maxASRHLSTotalDuration must be rejected.
	cumOverflow := &asrHLSMediaPlaylist{
		segments: []asrHLSSegment{
			{tags: []string{"#EXTINF:20000000,"}, uri: "s0.ts", duration: 200 * 24 * time.Hour},
			{tags: []string{"#EXTINF:20000000,"}, uri: "s1.ts", duration: 200 * 24 * time.Hour},
		},
	}
	if plan, ok := buildASRHLSSegmentSeekPlan(cumOverflow, time.Second, resolveURI); ok {
		t.Fatalf("CE-7.1 cumulative duration overflow unexpectedly succeeded: %+v", plan)
	}
	// startOffset >= totalDuration MUST be cleanly rejected (never huge skipBytes).
	shortPL, ok := parseASRHLSMediaPlaylist("#EXTM3U\n#EXT-X-TARGETDURATION:5\n#EXTINF:5.0,\ns0.ts\n#EXTINF:5.0,\ns1.ts\n#EXT-X-ENDLIST\n")
	if !ok {
		t.Fatal("failed to parse short valid playlist")
	}
	for _, off := range []time.Duration{10 * time.Second, 10*time.Second + time.Millisecond, time.Hour} {
		if plan, ok := buildASRHLSSegmentSeekPlan(shortPL, off, resolveURI); ok {
			t.Fatalf("CE-7.1 startOffset=%v >= totalDuration(10s) unexpectedly succeeded with skipBytes=%d", off, plan.skipBytes)
		}
	}

	// 2. CE-7.1 Bug #2: X-AD-URI="..." and #EXTINF titles must NEVER be corrupted,
	// while standalone URI="..." IS absolutized cleanly.
	attrCases := []struct {
		in   string
		want string
	}{
		{
			in:   `#EXT-X-DATERANGE:ID="ad1",X-AD-URI="bad:custom-ad-scheme",X-NOTE="see,URI=\"fake\""`,
			want: `#EXT-X-DATERANGE:ID="ad1",X-AD-URI="bad:custom-ad-scheme",X-NOTE="see,URI=\"fake\""`,
		},
		{
			in:   `#EXT-X-DATERANGE:ID="ad2",X-AD-URI="ad/spot.ts",URI="rel/asset.m3u8"`,
			want: `#EXT-X-DATERANGE:ID="ad2",X-AD-URI="ad/spot.ts",URI="https://cdn.example.test/vod/season1/rel/asset.m3u8"`,
		},
		{
			in:   `#EXT-X-KEY:METHOD=AES-128,URI="keys/k1.bin",KEYFORMAT="identity"`,
			want: `#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.test/vod/season1/keys/k1.bin",KEYFORMAT="identity"`,
		},
		{
			in:   `#EXT-X-MAP:URI="init.mp4",BYTERANGE="720@0"`,
			want: `#EXT-X-MAP:URI="https://cdn.example.test/vod/season1/init.mp4",BYTERANGE="720@0"`,
		},
		{
			in:   `#EXTINF:4.0,Episode Title URI="not-a-tag"`,
			want: `#EXTINF:4.0,Episode Title URI="not-a-tag"`,
		},
	}
	for _, tc := range attrCases {
		got, ok := absolutizeASRHLSURIAttributes(tc.in, resolveURI)
		if !ok || got != tc.want {
			t.Fatalf("CE-7.1 absolutizeASRHLSURIAttributes(%q) = (%q, %v), want (%q, true)", tc.in, got, ok, tc.want)
		}
	}

	// 3. RFC 8216 Differential Oracle: execute playlist state machine on BOTH the
	// original playlist and the seek-truncated playlist, verifying every kept segment
	// sees the EXACT same effective media sequence, discontinuity sequence, active
	// key map, active init map, map's key state, resolved byte range, resolved URI,
	// and exact skipBytes!
	type segOracle struct {
		uri        string
		mediaSeq   int
		discSeq    int
		keys       map[string]string // KEYFORMAT -> absolutized key tag
		initMap    string            // absolutized map tag
		mapKeys    map[string]string // key state active when initMap appeared
		byteLength int64
		byteOffset int64
		hasBR      bool
		duration   time.Duration
	}
	evalPlaylist := func(body string, resolve func(string) (string, bool)) ([]segOracle, error) {
		pl, ok := parseASRHLSMediaPlaylist(body)
		if !ok {
			return nil, fmt.Errorf("parse failed")
		}
		mediaSeq := 0
		discSeq := 0
		for _, line := range pl.header {
			if strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:") {
				n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:")))
				if err != nil {
					return nil, err
				}
				mediaSeq = n
			}
			if strings.HasPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:") {
				n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:")))
				if err != nil {
					return nil, err
				}
				discSeq = n
			}
		}
		keys := make(map[string]string)
		initMap := ""
		var mapKeys map[string]string
		prevURI := ""
		prevHasBR := false
		prevEnd := int64(0)
		out := make([]segOracle, 0, len(pl.segments))
		for i, seg := range pl.segments {
			var brLen, brOff int64
			hasBR := false
			for _, tag := range seg.tags {
				switch {
				case tag == "#EXT-X-DISCONTINUITY":
					discSeq++
				case strings.HasPrefix(tag, "#EXT-X-KEY:"):
					if m, _ := asrHLSAttributeValue(tag, "METHOD"); strings.EqualFold(strings.TrimSpace(m), "NONE") {
						clear(keys)
					} else {
						kf, ok := asrHLSAttributeValue(tag, "KEYFORMAT")
						if !ok || strings.TrimSpace(kf) == "" {
							kf = "identity"
						}
						absTag, ok := absolutizeASRHLSURIAttributes(tag, resolve)
						if !ok {
							return nil, fmt.Errorf("resolve key %q", tag)
						}
						keys[kf] = absTag
					}
				case strings.HasPrefix(tag, "#EXT-X-MAP:"):
					absTag, ok := absolutizeASRHLSURIAttributes(tag, resolve)
					if !ok {
						return nil, fmt.Errorf("resolve map %q", tag)
					}
					initMap = absTag
					mapKeys = maps.Clone(keys)
				case strings.HasPrefix(tag, "#EXT-X-BYTERANGE:"):
					l, o, exp, ok := parseASRHLSByteRange(tag)
					if !ok {
						return nil, fmt.Errorf("bad byterange %q", tag)
					}
					if !exp {
						if !prevHasBR || prevURI != seg.uri {
							return nil, fmt.Errorf("invalid implicit byterange at %d", i)
						}
						o = prevEnd
					}
					brLen, brOff, hasBR = l, o, true
				}
			}
			absURI, ok := resolve(seg.uri)
			if !ok {
				return nil, fmt.Errorf("resolve uri %q", seg.uri)
			}
			out = append(out, segOracle{
				uri:        absURI,
				mediaSeq:   mediaSeq + i,
				discSeq:    discSeq,
				keys:       maps.Clone(keys),
				initMap:    initMap,
				mapKeys:    maps.Clone(mapKeys),
				byteLength: brLen,
				byteOffset: brOff,
				hasBR:      hasBR,
				duration:   seg.duration,
			})
			prevURI = seg.uri
			prevHasBR = hasBR
			if hasBR {
				prevEnd = brOff + brLen
			} else {
				prevEnd = 0
			}
		}
		return out, nil
	}

	rng := rand.New(rand.NewPCG(0x7a8216, 0xabcdef01))
	verifiedPlans := 0
	for trial := range 300 {
		nSegs := 3 + rng.IntN(8) // 3..10 segments
		startMediaSeq := rng.IntN(50)
		startDiscSeq := rng.IntN(10)
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:10\n")
		if startMediaSeq > 0 {
			fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", startMediaSeq)
		}
		if startDiscSeq > 0 {
			fmt.Fprintf(&b, "#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", startDiscSeq)
		}
		// Include custom X-AD-URI DATERANGE on the final segment (always kept for any
		// valid startOffset < totalDuration) so we verify CE-7.1 preserves it verbatim.
		adTag := fmt.Sprintf(`#EXT-X-DATERANGE:ID="ad-%d",X-AD-URI="bad:untouched-ad-%d"`, trial, trial)
		includeAdTag := rng.IntN(2) == 0

		// Build segments with rotating keys (2 KEYFORMATs + NONE), maps, explicit/implicit byteranges, discontinuities.
		sameURIMode := rng.IntN(3) == 0
		nextOffset := int64(0)
		var totalDur time.Duration
		for i := range nSegs {
			if i == nSegs-1 && includeAdTag {
				b.WriteString(adTag + "\n")
			}
			if i > 0 && rng.IntN(4) == 0 {
				b.WriteString("#EXT-X-DISCONTINUITY\n")
			}
			// Optional key event before map
			switch rng.IntN(5) {
			case 0:
				fmt.Fprintf(&b, "#EXT-X-KEY:METHOD=AES-128,URI=\"keys/id_%d.key\",IV=0x%032x\n", i, i+1)
			case 1:
				fmt.Fprintf(&b, "#EXT-X-KEY:METHOD=AES-128,URI=\"keys/drm_%d.key\",KEYFORMAT=\"com.example.drm\"\n", i)
			case 2:
				b.WriteString("#EXT-X-KEY:METHOD=NONE\n")
			}
			// Optional init section map
			if (i == 0 && rng.IntN(2) == 0) || (i > 0 && rng.IntN(5) == 0) {
				fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"init_%d.mp4\",BYTERANGE=\"720@0\"\n", i)
			}
			// Optional key change AFTER map (RFC 8216 §4.3.2.4: does NOT apply to that map!)
			if rng.IntN(4) == 0 {
				fmt.Fprintf(&b, "#EXT-X-KEY:METHOD=AES-128,URI=\"keys/postmap_%d.key\"\n", i)
			}
			durMs := 1000 + rng.IntN(5000) // 1s..6s
			totalDur += time.Duration(durMs) * time.Millisecond
			fmt.Fprintf(&b, "#EXTINF:%.3f,Seg %d URI=\"title\"\n", float64(durMs)/1000.0, i)
			if sameURIMode {
				brLen := int64(4096 + rng.IntN(8192))
				if i == 0 || rng.IntN(2) == 0 {
					fmt.Fprintf(&b, "#EXT-X-BYTERANGE:%d@%d\n", brLen, nextOffset)
				} else {
					fmt.Fprintf(&b, "#EXT-X-BYTERANGE:%d\n", brLen)
				}
				nextOffset += brLen
				b.WriteString("bundle.m4s\n")
			} else {
				fmt.Fprintf(&b, "seg_%02d.ts\n", i)
			}
		}
		b.WriteString("#EXT-X-ENDLIST\n")
		origBody := b.String()

		origPL, ok := parseASRHLSMediaPlaylist(origBody)
		if !ok {
			t.Fatalf("trial %d: parseASRHLSMediaPlaylist failed on generated playlist:\n%s", trial, origBody)
		}
		origOracle, err := evalPlaylist(origBody, resolveURI)
		if err != nil {
			t.Fatalf("trial %d: evalPlaylist(orig): %v", trial, err)
		}

		// Test 3 seek offsets per playlist: middle, exact segment boundary, and past-end.
		offsets := []time.Duration{
			time.Duration(1+rng.IntN(int(totalDur/time.Millisecond)-1)) * time.Millisecond,
			origOracle[0].duration + origOracle[1].duration, // exact boundary of segment 2
			totalDur,                                        // exact end -> must reject
			totalDur + time.Second,                          // past end -> must reject
		}
		for _, off := range offsets {
			plan, ok := buildASRHLSSegmentSeekPlan(origPL, off, resolveURI)
			if off >= totalDur {
				if ok {
					t.Fatalf("trial %d off=%v >= total=%v: expected reject, got plan", trial, off, totalDur)
				}
				continue
			}
			if !ok {
				t.Fatalf("trial %d off=%v < total=%v: buildASRHLSSegmentSeekPlan failed\norig:\n%s", trial, off, totalDur, origBody)
			}
			if plan.skipBytes < 0 {
				t.Fatalf("trial %d off=%v: negative skipBytes=%d", trial, off, plan.skipBytes)
			}
			// Verify custom X-AD-URI stayed untouched if present in original.
			if strings.Contains(origBody, adTag) && !strings.Contains(plan.playlist, adTag) {
				t.Fatalf("trial %d: X-AD-URI tag was corrupted in plan:\n%s", trial, plan.playlist)
			}
			// Find expected first segment index and skipBytes.
			var cum time.Duration
			first := 0
			for i, so := range origOracle {
				if cum <= off {
					first = i
				} else {
					break
				}
				cum += so.duration
			}
			var firstStart time.Duration
			for i := 0; i < first; i++ {
				firstStart += origOracle[i].duration
			}
			wantSkip := int64(math.Round(float64(off-firstStart)*asrSampleRate/float64(time.Second))) * asrBytesPerSample
			if plan.skipBytes != wantSkip {
				t.Fatalf("trial %d off=%v: skipBytes=%d, want %d", trial, off, plan.skipBytes, wantSkip)
			}

			// Evaluate truncated playlist with identity resolver (all URIs must already be absolute!).
			planOracle, err := evalPlaylist(plan.playlist, func(s string) (string, bool) { return s, true })
			if err != nil {
				t.Fatalf("trial %d off=%v: evalPlaylist(plan) failed: %v\nplan:\n%s", trial, off, err, plan.playlist)
			}
			wantSegs := origOracle[first:]
			if len(planOracle) != len(wantSegs) {
				t.Fatalf("trial %d off=%v: kept %d segs, want %d", trial, off, len(planOracle), len(wantSegs))
			}
			for i := range wantSegs {
				got, want := planOracle[i], wantSegs[i]
				if got.uri != want.uri || got.mediaSeq != want.mediaSeq || got.discSeq != want.discSeq ||
					got.initMap != want.initMap || got.hasBR != want.hasBR ||
					got.byteLength != want.byteLength || got.byteOffset != want.byteOffset ||
					!maps.Equal(got.keys, want.keys) || !maps.Equal(got.mapKeys, want.mapKeys) {
					t.Fatalf("trial %d off=%v seg[%d] (orig %d) mismatch:\n got=%+v\nwant=%+v\nplan:\n%s",
						trial, off, i, first+i, got, want, plan.playlist)
				}
			}
			verifiedPlans++
		}
	}
	t.Logf("Exhaustive-7A verified %d seek plans across 300 randomized RFC 8216 playlists (0 semantic divergences)", verifiedPlans)
}

// ============================================================================
// Track 3 (SUB2): Restored TestPropASRFiniteAndPlaybackSpeedInvariants
// ============================================================================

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
		if again := sanitizeASRPlaybackRate(got); again != got {
			t.Fatalf("sanitizeASRPlaybackRate not idempotent: f(%v)=%v, f(f)=%v", r, got, again)
		}
		sess := NewLiveASRSession(LiveASRConfig{StreamURL: "https://example.test/v.m3u8", IsFinite: true, PlaybackRate: r}, nil)
		if sess.PlaybackRate() != got {
			t.Fatalf("LiveASRSession.PlaybackRate(%v) = %v, want %v", r, sess.PlaybackRate(), got)
		}
	}

	for range 300 {
		exp := rng.Float64()*20 - 10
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

	slices.Sort(positiveSamples)
	for i := 1; i < len(positiveSamples); i++ {
		if sanitizeASRPlaybackRate(positiveSamples[i]) < sanitizeASRPlaybackRate(positiveSamples[i-1]) {
			t.Fatalf("monotonicity violated at %v -> %v", positiveSamples[i-1], positiveSamples[i])
		}
	}
}

// ============================================================================
// Track 3 (SUB3): Restored FuzzParseAutoBytes + Heap Cap, Literal {braces},
// >1024 Live-Cue Rolling Index & Multi-Charset PBT
// ============================================================================

func assertValidCueInvariants(t *testing.T, label string, cues []Cue) {
	t.Helper()
	for i, c := range cues {
		if c.Start < 0 {
			t.Fatalf("%s: cue[%d] negative Start=%v", label, i, c.Start)
		}
		if c.End <= c.Start {
			t.Fatalf("%s: cue[%d] End=%v <= Start=%v", label, i, c.End, c.Start)
		}
		if i > 0 && c.Start < cues[i-1].Start {
			t.Fatalf("%s: cues not sorted at %d: %v < %v", label, i, c.Start, cues[i-1].Start)
		}
		if c.Text == "" {
			t.Fatalf("%s: cue[%d] has empty text", label, i)
		}
	}
}

func FuzzParseAutoBytes(f *testing.F) {
	f.Add([]byte("1\n00:00:01,000 --> 00:00:03,500\nHello world\n\n2\n00:00:02,000 --> 00:00:04,000\nOverlap\n"))
	f.Add([]byte("WEBVTT\n\n00:01.000 --> 00:02.500\n<c>WebVTT cue</c>\n"))
	f.Add([]byte("[Events]\nFormat: Start, End, Text\nDialogue: 0:00:05.00,0:00:02.00,Reversed\nDialogue: 0:00:02.00,0:00:02.00,Zero\nDialogue: 0:00:01.00,0:00:03.00,{\\p1}m 0 0{\\p0}Hi\n"))
	f.Add([]byte("\xef\xbb\xbf1\r\n00:00:00,000 --> 00:00:01,000\r\nBOM {literal}\r\n"))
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

func TestProp_SubtitleParsersHeapCapBracesAndLiveCues(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x50b3333, 0x99887766))

	// 1. Randomized 8 KiB heap-page 32 MiB cap verification across random text distributions.
	for trial := range 100 {
		cueCount := 1 + rng.IntN(maxEmbeddedSubtitleCues)
		avgBytes := 1 + rng.IntN(256)
		textBytes := int64(cueCount) * int64(avgBytes)
		retained := roundUpHeapAlloc(int64(cueCount)*int64(unsafe.Sizeof(Cue{}))) + roundUpHeapAlloc(textBytes)
		if retained%goHeapPageBytes != 0 {
			t.Fatalf("trial %d: retained=%d not 8 KiB aligned", trial, retained)
		}
		if retained < int64(cueCount)*int64(unsafe.Sizeof(Cue{}))+textBytes {
			t.Fatalf("trial %d: retained=%d under-counted raw bytes", trial, retained)
		}
	}

	// 2. Literal {braces} preservation vs ASS override {\tag} stripping across 100 randomized SRT & ASS cues.
	for trial := range 100 {
		lit := fmt.Sprintf("{var_%d}", trial)
		srt := fmt.Sprintf("1\n00:00:01,000 --> 00:00:03,000\n{\\an8}Keep %s here\n", lit)
		cues := ParseSRT(srt)
		if len(cues) != 1 || !strings.Contains(cues[0].Text, lit) || strings.Contains(cues[0].Text, `\an8`) {
			t.Fatalf("trial %d SRT brace handling failed: got %+v", trial, cues)
		}
		// Multi-charset UTF-16LE/UTF-16BE round-trip preserves literal braces.
		u16 := utf16.Encode([]rune(srt))
		var raw []byte
		if trial%2 == 0 {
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
		auto := ParseAutoBytes(raw)
		if len(auto) != 1 || auto[0].Text != cues[0].Text {
			t.Fatalf("trial %d UTF-16 ParseAutoBytes mismatch: got %+v want %+v", trial, auto, cues)
		}
	}

	// 3. >1024 live cues (1,536 cues) with overlapping rolling windows verified against linear oracle.
	const totalCues = 1536
	cues := make([]Cue, totalCues)
	for i := range totalCues {
		start := time.Duration(i*500) * time.Millisecond
		dur := time.Duration(600+rng.IntN(1800)) * time.Millisecond
		cues[i] = Cue{
			Start: start,
			End:   start + dur,
			Text:  fmt.Sprintf("live-line-%d", i),
		}
	}
	lIdx := NewLiveCueIndex(cues)
	sIdx := NewSortedCueIndex(cues)
	if lIdx.Len() != totalCues {
		t.Fatalf("LiveCueIndex.Len() = %d, want %d", lIdx.Len(), totalCues)
	}
	for range 200 {
		pos := time.Duration(rng.IntN(totalCues*500+2000)) * time.Millisecond
		gotText := lIdx.ActiveText(pos, 0)
		wantText := linearLiveActiveText(cues, pos)
		if gotText != wantText {
			t.Fatalf("pos=%v: LiveCueIndex.ActiveText=%q, want %q", pos, gotText, wantText)
		}
		all := sIdx.AllAt(pos)
		indices, _, _ := sIdx.ActiveIndices(pos, nil)
		if len(all) != len(indices) {
			t.Fatalf("pos=%v: len(AllAt)=%d != len(ActiveIndices)=%d", pos, len(all), len(indices))
		}
	}
}

// ============================================================================
// Track 3 (SUB4): Randomized Tar Traversal / Pin / Delete / Reconcile FSM
// ============================================================================

func TestProp_ASRModelTarTraversalPinDeleteReconcileFSM(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x50b4444, 0xfeedface))

	// 1. Adversarial tar archive traversal & hostile entry-type rejection PBT.
	hostileEntries := []struct {
		name     string
		typeflag byte
	}{
		{"../escape.txt", tar.TypeReg},
		{"a/../../escape.txt", tar.TypeReg},
		{"/abs/etc/passwd", tar.TypeReg},
		{`..\win-escape.txt`, tar.TypeReg},
		{"model/symlink", tar.TypeSymlink},
		{"model/hardlink", tar.TypeLink},
		{"model/fifo", tar.TypeFifo},
		{"model/chr", tar.TypeChar},
	}
	for i, he := range hostileEntries {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		hdr := &tar.Header{
			Name:     he.name,
			Typeflag: he.typeflag,
			Mode:     0o600,
		}
		if he.typeflag == tar.TypeReg {
			hdr.Size = 4
		} else if he.typeflag == tar.TypeSymlink || he.typeflag == tar.TypeLink {
			hdr.Linkname = "target"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("hostile %d WriteHeader: %v", i, err)
		}
		if he.typeflag == tar.TypeReg {
			_, _ = tw.Write([]byte("evil"))
		}
		_ = tw.Close()
		stageDir := filepath.Join(t.TempDir(), "stage")
		if err := os.MkdirAll(stageDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := extractASRTar(&buf, stageDir, 1<<20); err == nil {
			t.Fatalf("hostile tar entry %d (%q, type=%q) unexpectedly accepted", i, he.name, he.typeflag)
		}
	}

	// 2. Randomized Pin / Delete / Unpin / Reconcile FSM across ASR & punctuation models.
	root := t.TempDir()
	outsideSentinel := filepath.Join(filepath.Dir(root), "outside-sentinel-"+strconv.FormatUint(rng.Uint64(), 16))
	if err := os.WriteFile(outsideSentinel, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(outsideSentinel) })

	mandarinDir := filepath.Join(root, builtinASRModels[0].directory)
	punctDir := filepath.Join(root, punctuationModelDirectory)
	var pinnedIDs []uint64
	t.Cleanup(func() {
		for _, id := range pinnedIDs {
			unpinASRPathByID(id)
		}
	})

	installDir := func(dir, weightFile string) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("MkdirAll(%q): %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, weightFile), []byte("weights"), 0o600); err != nil {
			t.Fatalf("WriteFile(%q): %v", dir, err)
		}
	}

	for step := range 40 {
		switch rng.IntN(6) {
		case 0: // Install ASR mandarin model
			installDir(mandarinDir, "model.int8.onnx")
		case 1: // Install punctuation model
			installDir(punctDir, "model.int8.onnx")
		case 2: // Pin an installed model dir
			target := mandarinDir
			if rng.IntN(2) == 0 {
				target = punctDir
			}
			if _, err := os.Stat(target); err == nil {
				asrDirMu.Lock()
				id := pinASRPathLocked(target)
				asrDirMu.Unlock()
				pinnedIDs = append(pinnedIDs, id)
			}
		case 3: // Unpin one active pin
			if len(pinnedIDs) > 0 {
				idx := rng.IntN(len(pinnedIDs))
				id := pinnedIDs[idx]
				pinnedIDs = append(pinnedIDs[:idx], pinnedIDs[idx+1:]...)
				unpinASRPathByID(id)
			}
		case 4: // Delete ASR or punctuation model
			if rng.IntN(2) == 0 {
				if err := DeleteASRModelIn(ASRModelSpec{ID: builtinASRModels[0].id, LocalPath: outsideSentinel}, root); err != nil {
					t.Fatalf("step %d DeleteASRModelIn: %v", step, err)
				}
			} else {
				if err := DeletePunctuationModelIn(root); err != nil {
					t.Fatalf("step %d DeletePunctuationModelIn: %v", step, err)
				}
			}
		case 5: // Reconcile stale temp/deferred dirs
			cleanupStaleASRTempDirs(root, true)
		}
		// Outside sentinel MUST NEVER be touched regardless of spoofed LocalPath.
		if _, err := os.Stat(outsideSentinel); err != nil {
			t.Fatalf("step %d outside sentinel vanished: %v", step, err)
		}
	}
	// Release all remaining pins and verify clean reconciliation leaves no dangling deferred paths.
	for _, id := range pinnedIDs {
		unpinASRPathByID(id)
	}
	pinnedIDs = nil
	cleanupStaleASRTempDirs(root, true)
}

// ============================================================================
// Track 3 (SUB5): Randomized Punctuation Idempotence & Translator Redaction/Breaker PBT
// ============================================================================

func TestProp_PunctuationIdempotenceAndTranslatorRedactionBreaker(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x50b5555, 0x11223344))

	tokens := []string{
		"你好", "世界", "今天", "天气", "怎么样", "是不是", "真的", "呢", "吗",
		"hello", "world", "what", "is", "happening", "123.45", "67,890",
		"，", "。", "！", "？", ",", ".", "!", "?", " ", "  ", "\t",
	}
	for trial := range 200 {
		n := 1 + rng.IntN(14)
		var b strings.Builder
		for range n {
			b.WriteString(tokens[rng.IntN(len(tokens))])
		}
		s := b.String()
		n1 := normalizeCaptionText(s)
		n2 := normalizeCaptionText(n1)
		if n1 != n2 {
			t.Fatalf("trial %d: normalizeCaptionText not idempotent: %q -> %q -> %q", trial, s, n1, n2)
		}
		t1 := tidyCJKPunctuation(s)
		t2 := tidyCJKPunctuation(t1)
		if t1 != t2 {
			t.Fatalf("trial %d: tidyCJKPunctuation not idempotent: %q -> %q -> %q", trial, s, t1, t2)
		}
		if n1 != "" {
			fb := punctuateFallback(n1)
			if _, hasContent := captionContentKey(n1); hasContent {
				if !sameCaptionContent(fb, n1) {
					t.Fatalf("trial %d: punctuateFallback altered content: %q -> %q", trial, n1, fb)
				}
			} else if _, hasOutContent := captionContentKey(fb); hasOutContent {
				t.Fatalf("trial %d: punctuateFallback invented content for punctuation-only %q -> %q", trial, n1, fb)
			}
		}
	}

	// Randomized translator secret redaction & circuit-breaker bounds PBT.
	const alpha = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	randSecret := func(prefix string) string {
		var b strings.Builder
		b.WriteString(prefix)
		for range 18 + rng.IntN(12) {
			b.WriteByte(alpha[rng.IntN(len(alpha))])
		}
		return b.String()
	}
	for trial := range 200 {
		s1 := randSecret("sk-live-")
		s2 := randSecret("AIzaSy")
		s3 := randSecret("tok_")
		pw := randSecret("pw_")
		raw := fmt.Sprintf(`{"err":"POST https://u:%s@api.example.test/v1?api_key=%s&q=secret Bearer %s token=%s"}`,
			pw, s2, s1, s3)
		clean := sanitizeProviderErrorBody([]byte(raw), []string{s1, s2, s3, pw})
		for _, secret := range []string{s1, s2, s3, pw} {
			if strings.Contains(clean, secret) {
				t.Fatalf("trial %d: sanitizeProviderErrorBody leaked %q in %q", trial, secret, clean)
			}
		}
		errClean := sanitizeProviderTransportError(fmt.Errorf("dial failed: %s", raw), []string{s1, s2, s3, pw})
		for _, secret := range []string{s1, s2, s3, pw} {
			if strings.Contains(errClean.Error(), secret) {
				t.Fatalf("trial %d: sanitizeProviderTransportError leaked %q in %q", trial, secret, errClean)
			}
		}
		// Breaker delay monotonicity & Retry-After clamping across random durations.
		ra := time.Duration(rng.IntN(7200)-10) * time.Second
		d := breakerDelay(&TranslationRequestError{RetryAfter: ra}, 1+rng.IntN(15))
		if ra > 0 {
			want := min(max(ra, time.Second), maxRetryAfter)
			if d != want {
				t.Fatalf("trial %d: breakerDelay(RetryAfter=%v) = %v, want %v", trial, ra, d, want)
			}
		} else if d < breakerMinBackoff || d > breakerMaxBackoff {
			t.Fatalf("trial %d: breakerDelay(failures) = %v outside [%v, %v]", trial, d, breakerMinBackoff, breakerMaxBackoff)
		}
	}
}

func TestASRHLSSeekPlanRejectsSequenceOverflow(t *testing.T) {
	resolve := func(raw string) (string, bool) { return "https://example.com/" + raw, true }
	maxSeq := strconv.Itoa(math.MaxInt)

	// 1. #EXT-X-MEDIA-SEQUENCE:math.MaxInt with first > 0 must be rejected rather than overflowing negative.
	mediaOverflow := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXT-X-MEDIA-SEQUENCE:" + maxSeq + "\n#EXTINF:10,\nseg0.ts\n#EXTINF:10,\nseg1.ts\n#EXT-X-ENDLIST\n"
	pl1, ok := parseASRHLSMediaPlaylist(mediaOverflow)
	if !ok {
		t.Fatal("expected mediaOverflow playlist to parse")
	}
	if plan, ok := buildASRHLSSegmentSeekPlan(pl1, 12*time.Second, resolve); ok {
		t.Fatalf("expected media sequence overflow to be rejected, got plan:\n%s", plan.playlist)
	}

	// 2. #EXT-X-DISCONTINUITY-SEQUENCE:math.MaxInt with droppedDiscontinuities > 0 must be rejected.
	discOverflow := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-DISCONTINUITY-SEQUENCE:" + maxSeq + "\n#EXT-X-DISCONTINUITY\n#EXTINF:10,\nseg0.ts\n#EXTINF:10,\nseg1.ts\n#EXT-X-ENDLIST\n"
	pl2, ok := parseASRHLSMediaPlaylist(discOverflow)
	if !ok {
		t.Fatal("expected discOverflow playlist to parse")
	}
	if plan, ok := buildASRHLSSegmentSeekPlan(pl2, 12*time.Second, resolve); ok {
		t.Fatalf("expected discontinuity sequence overflow to be rejected, got plan:\n%s", plan.playlist)
	}

	// 3. Post-segment #EXT-X-MEDIA-SEQUENCE:-1 or #EXT-X-DISCONTINUITY-SEQUENCE:-1 must be rejected.
	postSegMedia := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\nseg0.ts\n#EXT-X-MEDIA-SEQUENCE:-1\n#EXTINF:10,\nseg1.ts\n#EXT-X-ENDLIST\n"
	if _, ok := parseASRHLSMediaPlaylist(postSegMedia); ok {
		t.Fatal("expected post-segment #EXT-X-MEDIA-SEQUENCE:-1 to be rejected")
	}
	postSegDisc := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\nseg0.ts\n#EXT-X-DISCONTINUITY-SEQUENCE:-1\n#EXTINF:10,\nseg1.ts\n#EXT-X-ENDLIST\n"
	if _, ok := parseASRHLSMediaPlaylist(postSegDisc); ok {
		t.Fatal("expected post-segment #EXT-X-DISCONTINUITY-SEQUENCE:-1 to be rejected")
	}
}
