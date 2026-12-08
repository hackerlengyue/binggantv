package subtitle

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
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
