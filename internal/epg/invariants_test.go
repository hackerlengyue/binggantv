package epg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ulikunitz/xz"
)

func buildXMLTVBenchPayload(numChannels, numProgrammes int) []byte {
	var buf bytes.Buffer
	buf.Grow(numProgrammes * 160)
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n<tv>\n")
	for c := 0; c < numChannels; c++ {
		fmt.Fprintf(&buf, `<channel id="ch%d"><display-name>Channel %d</display-name></channel>`+"\n", c, c)
	}
	for i := 0; i < numProgrammes; i++ {
		ch := i % numChannels
		day := 1 + (i/48)%28
		hour := (i / 2) % 24
		minStart := (i % 2) * 30
		minStop := minStart + 29
		fmt.Fprintf(&buf,
			`<programme start="202604%02d%02d%02d00 +0800" stop="202604%02d%02d%02d59 +0800" channel="ch%d"><title lang="zh">News &amp; Sports %d</title><desc>Daily live broadcast coverage %d.</desc></programme>`+"\n",
			day, hour, minStart, day, hour, minStop, ch, i, i)
	}
	buf.WriteString("</tv>\n")
	return buf.Bytes()
}

func BenchmarkParseXMLTV(b *testing.B) {
	payload := buildXMLTVBenchPayload(200, 100_000)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		guide, err := ParseXMLTV(bytes.NewReader(payload))
		if err != nil {
			b.Fatalf("ParseXMLTV failed: %v", err)
		}
		if guide == nil || len(guide.ProgramsByChannel) == 0 {
			b.Fatal("empty guide")
		}
	}
}

func TestInvariant_ParseXtreamTimezoneAntisymmetryAndBounds(t *testing.T) {
	const maxOffset = 14 * 3600

	for h := 0; h <= 14; h++ {
		for m := 0; m < 60; m += 15 {
			if h == 14 && m != 0 {
				continue
			}
			forms := [][2]string{
				{fmt.Sprintf("+%02d%02d", h, m), fmt.Sprintf("-%02d%02d", h, m)},
				{fmt.Sprintf("+%02d:%02d", h, m), fmt.Sprintf("-%02d:%02d", h, m)},
				{fmt.Sprintf("UTC+%02d:%02d", h, m), fmt.Sprintf("UTC-%02d:%02d", h, m)},
				{fmt.Sprintf("GMT+%02d:%02d", h, m), fmt.Sprintf("GMT-%02d:%02d", h, m)},
			}
			if m == 0 {
				forms = append(forms,
					[2]string{fmt.Sprintf("UTC+%d", h), fmt.Sprintf("UTC-%d", h)},
					[2]string{fmt.Sprintf("GMT+%d", h), fmt.Sprintf("GMT-%d", h)},
				)
			}
			for _, pair := range forms {
				posOff, posOK := parseXtreamTimezoneOffset(pair[0])
				negOff, negOK := parseXtreamTimezoneOffset(pair[1])
				if !posOK || !negOK {
					t.Fatalf("expected both %q and %q to parse, got (%v,%v)", pair[0], pair[1], posOK, negOK)
				}
				if posOff != -negOff {
					t.Fatalf("antisymmetry violated for (%q,%q): %d != -%d", pair[0], pair[1], posOff, negOff)
				}
				if posOff < -maxOffset || posOff > maxOffset || negOff < -maxOffset || negOff > maxOffset {
					t.Fatalf("offset out of [-14h, +14h] bounds: %d, %d", posOff, negOff)
				}
			}
		}
	}

	// Out-of-bounds and malformed offsets must be rejected.
	for _, bad := range []string{"+14:01", "-14:01", "+15:00", "-23:59", "+00:60", "+9999", "UTC+14:30", "UTC+25", "+8", "-8", "++0800", ""} {
		if off, ok := parseXtreamTimezoneOffset(bad); ok {
			t.Fatalf("parseXtreamTimezoneOffset(%q) unexpectedly succeeded with %d", bad, off)
		}
	}

	// Crash-freedom and bounds on seeded arbitrary strings.
	rng := rand.New(rand.NewPCG(2026, 408))
	chars := "UTCGMT+-:0123456789/ _AmericaEuropeAsia\x00\n"
	for i := 0; i < 500; i++ {
		n := rng.IntN(80)
		b := make([]byte, n)
		for j := range b {
			b[j] = chars[rng.IntN(len(chars))]
		}
		s := string(b)
		if off, ok := parseXtreamTimezoneOffset(s); ok {
			if off < -maxOffset || off > maxOffset {
				t.Fatalf("parseXtreamTimezoneOffset(%q) = %d out of bounds", s, off)
			}
		}
		_ = ParseXtreamTimezone(s)
	}
}

func TestInvariant_XMLTVResourceBudgetsAndWellFormedness(t *testing.T) {
	t.Run("token_cap_enforced", func(t *testing.T) {
		hugeComment := "<!--" + strings.Repeat("a", maxXMLTVTokenBytes+16) + "-->"
		feed := "<tv>" + hugeComment + "</tv>"
		_, err := ParseXMLTV(strings.NewReader(feed))
		if !errors.Is(err, errXMLTVTokenTooLarge) {
			t.Fatalf("expected errXMLTVTokenTooLarge, got %v", err)
		}
	})

	t.Run("depth_cap_enforced", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("<tv>")
		for i := 0; i < maxXMLTVSkipDepth+5; i++ {
			sb.WriteString("<a>")
		}
		for i := 0; i < maxXMLTVSkipDepth+5; i++ {
			sb.WriteString("</a>")
		}
		sb.WriteString("</tv>")
		_, err := ParseXMLTV(strings.NewReader(sb.String()))
		if !errors.Is(err, errXMLTVElementTooDeep) {
			t.Fatalf("expected errXMLTVElementTooDeep, got %v", err)
		}
	})

	t.Run("timestamp_cap_and_start_le_end", func(t *testing.T) {
		overlong := "20260401120000 " + strings.Repeat(" ", maxXMLTVTimestampBytes) + "+0800"
		if _, ok := parseXMLTVTime(overlong); ok {
			t.Fatal("expected overlong timestamp to be rejected")
		}
		// Valid + inverted (stop < start) programmes: inverted must be dropped,
		// every accepted programme with non-zero Stop must satisfy Start <= Stop.
		feed := `<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="c1"><display-name>One</display-name></channel>
  <programme start="20260401120000 +0800" stop="20260401110000 +0800" channel="c1"><title>Inverted</title></programme>
  <programme start="20260401120000 +0800" stop="20260401120000 +0800" channel="c1"><title>Equal</title></programme>
  <programme start="20260401120000 +0800" stop="20260401130000 +0800" channel="c1"><title>Valid</title></programme>
</tv>`
		guide, err := ParseXMLTV(strings.NewReader(feed))
		if err != nil {
			t.Fatalf("ParseXMLTV failed: %v", err)
		}
		progs := guide.ProgramsByChannel["c1"]
		if len(progs) != 2 {
			t.Fatalf("expected 2 valid programmes (inverted dropped), got %d: %+v", len(progs), progs)
		}
		for _, p := range progs {
			if !p.Stop.IsZero() && p.Stop.Before(p.Start) {
				t.Fatalf("invariant violated: stop %v < start %v", p.Stop, p.Start)
			}
		}
	})

	t.Run("strict_well_formedness_rejections", func(t *testing.T) {
		badDocs := []string{
			`<notv></notv>`,
			`<tv><channel id="c1"><display-name>A</channel></tv>`,
			`<tv></tv><extra/>`,
			`junk<tv></tv>`,
			`<tv><programme start="20260401120000 +0000" channel="c1"><title>Unclosed`,
		}
		for _, doc := range badDocs {
			if _, err := decodeXMLTV(strings.NewReader(doc)); err == nil {
				t.Fatalf("decodeXMLTV unexpectedly accepted malformed XML: %q", doc)
			}
		}
	})
}

func xzCompressBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := xz.NewWriter(&buf)
	if err != nil {
		t.Fatalf("xz.NewWriter: %v", err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatalf("xz write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("xz close: %v", err)
	}
	return buf.Bytes()
}

func TestInvariant_XZBudgetCapAndNestedMagicRejection(t *testing.T) {
	t.Run("xz_input_budget_cap", func(t *testing.T) {
		payload := bytes.Repeat([]byte("A"), 4096)
		compressed := xzCompressBytes(t, payload)
		capErr := errors.New("xz input cap reached")
		r, err := newXZReaderWithLimit(bytes.NewReader(compressed), int64(len(compressed)/2), xzMaxDictSize, capErr)
		if err == nil {
			_, err = io.ReadAll(r)
		}
		if !errors.Is(err, capErr) {
			t.Fatalf("expected xz input cap error, got %v", err)
		}
	})

	t.Run("nested_xz_magic_rejected", func(t *testing.T) {
		inner := xzCompressBytes(t, []byte(`<tv><channel id="c1"><display-name>C1</display-name></channel></tv>`))
		outer := xzCompressBytes(t, inner)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "xz")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(outer)
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		u, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		body, err := openResponse(ctx, srv.Client(), u, nil)
		if body != nil {
			_ = body.Close()
		}
		if !errors.Is(err, errMultipleXZLayers) {
			t.Fatalf("expected errMultipleXZLayers for nested XZ payload, got %v", err)
		}
	})
}

func TestInvariant_XMLTVEntityParsingAndLargeFeedNoFallback(t *testing.T) {
	t.Run("leading_zero_char_refs_and_one_byte_reads", func(t *testing.T) {
		raw := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv>` +
			`<channel id="ch&amp;1"><display-name>Alpha &amp; &#00000000000000000066; &#x000000000000000043;</display-name></channel>` +
			`<programme start="20260401000000 +0000" stop="20260401010000 +0000" channel="ch&amp;1">` +
			`<title>News &amp; &#00000000000000000065;&#x000000000000000042;</title>` +
			`<sub-title>Ignored &amp; &#00000000000000000067; text</sub-title>` +
			`<desc>Line &lt;1&gt; &quot;ok&quot; &apos;yes&apos; &#00000000000000000090;</desc>` +
			`</programme>` +
			`</tv>`
		// iotest.OneByteReader forces every single byte of every entity to cross a chunk boundary.
		g, err := ParseXMLTV(iotest.OneByteReader(strings.NewReader(raw)))
		if err != nil {
			t.Fatalf("ParseXMLTV failed on valid 1-byte-chunked entities: %v", err)
		}
		progs := g.ProgramsByChannel["ch&1"]
		if len(progs) != 1 {
			t.Fatalf("got %d programmes, want 1", len(progs))
		}
		if progs[0].Title != "News & AB" {
			t.Fatalf("title = %q, want %q", progs[0].Title, "News & AB")
		}
		if progs[0].Desc != `Line <1> "ok" 'yes' Z` {
			t.Fatalf("desc = %q, want %q", progs[0].Desc, `Line <1> "ok" 'yes' Z`)
		}
	})

	t.Run("large_over_16MiB_valid_feed_with_entities_succeeds_in_strict_pass", func(t *testing.T) {
		// Stream a >16.5 MiB valid XMLTV feed (above the 16 MiB lenient fallback cap)
		// containing leading-zero numeric entities and &amp; across 32 KiB buffer boundaries.
		const targetBytes = maxLenientXMLTVBytes + (512 << 10)
		pad := strings.Repeat("x", 900)
		item := `<programme start="20260401000000 +0000" stop="20260401010000 +0000" channel="c1">` +
			`<title>Show &amp; &#00000000000000000065;</title>` +
			`<sub-title>` + pad + ` &amp; &#x000000000000000042;</sub-title>` +
			`</programme>` + "\n"
		reps := targetBytes/len(item) + 1
		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			_, _ = io.WriteString(pw, `<?xml version="1.0" encoding="UTF-8"?><!DOCTYPE tv [<!-- [ --> <?pi ] ?>]><tv><channel id="c1"><display-name>C &amp; &#00000000000000000049;</display-name></channel>`+"\n")
			for range reps {
				if _, err := io.WriteString(pw, item); err != nil {
					return
				}
			}
			_, _ = io.WriteString(pw, "</tv>\n")
		}()
		g, err := ParseXMLTV(pr)
		if err != nil {
			t.Fatalf("valid >16 MiB XMLTV feed with entities failed strict pass: %v", err)
		}
		if got := len(g.ProgramsByChannel["c1"]); got != reps {
			t.Fatalf("programmes = %d, want %d", got, reps)
		}
	})
}
