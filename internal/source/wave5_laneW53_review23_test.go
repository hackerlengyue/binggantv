package source

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf16"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// review23UTF16 encodes s as BOM-prefixed UTF-16LE or UTF-16BE.
func review23UTF16(s string, le bool) []byte {
	units := utf16.Encode([]rune(s))
	out := make([]byte, 0, 2+len(units)*2)
	if le {
		out = append(out, 0xFF, 0xFE)
	} else {
		out = append(out, 0xFE, 0xFF)
	}
	for _, u := range units {
		if le {
			out = append(out, byte(u), byte(u>>8))
		} else {
			out = append(out, byte(u>>8), byte(u))
		}
	}
	return out
}

// review23Serve serves part as a 206 range response for sniff requests carrying
// Range and either full (the complete body) or fullStatus for the un-ranged retry.
func review23Serve(t *testing.T, ct string, part []byte, spanTotal int, full []byte, fullStatus int) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var rangedHits, fullHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ct)
		if r.Header.Get("Range") != "" {
			rangedHits.Add(1)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(part)-1, spanTotal))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(part)
			return
		}
		fullHits.Add(1)
		if fullStatus != 0 {
			w.WriteHeader(fullStatus)
			return
		}
		_, _ = w.Write(full)
	}))
	t.Cleanup(srv.Close)
	return srv, &rangedHits, &fullHits
}

func review23Sniff(t *testing.T, srv *httptest.Server) SniffOutcome {
	t.Helper()
	return NewPlaylistSniffer(srv.Client()).Sniff(t.Context(), srv.URL, nil, "")
}

// TestWave5LaneW53Review23MalformedTextNeverCachesTXT is the P3 regression for
// malformed UTF-16 (unpaired surrogate) and BOM-less legacy bytes whose invalid
// 0xFF byte the decoder drops: both decoded into a spurious "name,url" TXT line
// and were cached as a playlist even though the payload is raw PCM under
// audio/L16. Each malformed case must stay a cacheable raw-media single stream
// with no full-GET retry, while literal valid UTF-8 U+FFFD stays reliable text
// and valid UTF-16 playlists keep classifying as a TXT playlist.
func TestWave5LaneW53Review23MalformedTextNeverCachesTXT(t *testing.T) {
	textLE := review23UTF16(",https://x.test/\n", true)
	unpairedLE := append([]byte{0xFF, 0xFE, 0x00, 0xD8}, textLE...)
	textBE := review23UTF16(",https://x.test/\n", false)
	unpairedBE := append([]byte{0xFE, 0xFF, 0xD8, 0x00}, textBE...)
	bomlessFF := []byte("新闻,ht\xFFtps://x.test/\n")

	for _, tc := range []struct {
		name string
		part []byte
	}{
		{"UTF-16LE unpaired high surrogate", unpairedLE},
		{"UTF-16BE unpaired high surrogate", unpairedBE},
		{"BOM-less dropped 0xFF", bomlessFF},
	} {
		t.Run(tc.name+" 206 stays raw media without retry", func(t *testing.T) {
			srv, ranged, fullHits := review23Serve(t, "audio/L16", tc.part, 131072, nil, http.StatusServiceUnavailable)
			sniffer := NewPlaylistSniffer(srv.Client())
			for range 2 {
				out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
				if out.Kind != SniffOutcomeSingleStream || !out.Cacheable || out.Detail != "媒体流" {
					t.Fatalf("%s = %+v, want a cacheable raw-media single stream", tc.name, out)
				}
			}
			if ranged.Load() != 1 || fullHits.Load() != 0 {
				t.Fatalf("hits = (ranged=%d, full=%d), want (1, 0): no full-GET retry", ranged.Load(), fullHits.Load())
			}
		})
	}

	t.Run("literal U+FFFD UTF-8 stays reliable TXT", func(t *testing.T) {
		part := []byte("新闻,https://x.test/\uFFFD\n")
		srv, ranged, fullHits := review23Serve(t, "audio/L16", part, len(part), nil, 0)
		out := review23Sniff(t, srv)
		if out.Kind != SniffOutcomePlaylist || !out.Cacheable || !strings.Contains(out.Detail, "TXT") {
			t.Fatalf("literal U+FFFD = %+v, want a cacheable TXT playlist", out)
		}
		if ranged.Load() != 1 || fullHits.Load() != 0 {
			t.Fatalf("hits = (ranged=%d, full=%d), want (1, 0)", ranged.Load(), fullHits.Load())
		}
	})

	for _, enc := range []struct {
		name string
		le   bool
	}{{"UTF-16LE", true}, {"UTF-16BE", false}} {
		t.Run("valid "+enc.name+" TXT playlist stays a playlist", func(t *testing.T) {
			part := review23UTF16("新闻,https://x.test/live\n", enc.le)
			srv, ranged, fullHits := review23Serve(t, "audio/L16", part, len(part), nil, 0)
			out := review23Sniff(t, srv)
			if out.Kind != SniffOutcomePlaylist || !out.Cacheable || !strings.Contains(out.Detail, "TXT") {
				t.Fatalf("valid %s = %+v, want a cacheable TXT playlist", enc.name, out)
			}
			if ranged.Load() != 1 || fullHits.Load() != 0 {
				t.Fatalf("hits = (ranged=%d, full=%d), want (1, 0)", ranged.Load(), fullHits.Load())
			}
		})
	}

	t.Run("text/plain keeps the existing lossy TXT behavior", func(t *testing.T) {
		part := append([]byte(nil), bomlessFF...)
		srv, ranged, fullHits := review23Serve(t, "text/plain", part, len(part), nil, 0)
		out := review23Sniff(t, srv)
		if out.Kind != SniffOutcomePlaylist || !out.Cacheable || !strings.Contains(out.Detail, "TXT") {
			t.Fatalf("text/plain lossy = %+v, want the existing cacheable TXT classification", out)
		}
		if ranged.Load() != 1 || fullHits.Load() != 0 {
			t.Fatalf("hits = (ranged=%d, full=%d), want (1, 0)", ranged.Load(), fullHits.Load())
		}
	})
}

// TestWave5LaneW53Review23SplitGBKCharacterRetriesToTXT is the P3 regression for
// a 206 audio/L16 range boundary inside a GBK or GB18030 character: the dangling
// lead/prefix bytes must make the prefix tentative TXT (full GET retry) instead
// of caching a raw-media single stream, including when an earlier channel line is
// already complete. Genuine binary tails that do not decode cleanly as GB18030
// must stay raw media.
func TestWave5LaneW53Review23SplitGBKCharacterRetriesToTXT(t *testing.T) {
	t.Run("GBK split after first byte of 视", func(t *testing.T) {
		full, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("新闻中央电视台卫视综合经济科技纪录教育, 　https://fixture.test/视/live\n"))
		if err != nil {
			t.Fatalf("encode GBK playlist: %v", err)
		}
		// Split inside the URL's 视 (the name also contains 视 in 电视台); the
		// clean head then ends with the unfinished "…/fixture.test/" entry.
		split := bytes.LastIndex(full, []byte{0xCA, 0xD3})
		if split < 0 {
			t.Fatal("GBK fixture has no 视 (CA D3)")
		}
		part := full[:split+1]
		if part[len(part)-1] != 0xCA {
			t.Fatalf("fixture split ends with % x, want the 视 lead byte 0xCA", part[len(part)-2:])
		}
		review23ExpectRetryToTXT(t, "audio/L16", part, full)
	})

	t.Run("GB18030 4-byte 𠀀 split after 1/2/3 bytes", func(t *testing.T) {
		full, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("新闻, 　https://fixture.test/𠀀/live\n"))
		if err != nil {
			t.Fatalf("encode GB18030 playlist: %v", err)
		}
		idx := bytes.Index(full, []byte{0x95, 0x32, 0x82, 0x36})
		if idx < 0 {
			t.Fatalf("GB18030 fixture has no 𠀀 (95 32 82 36): % x", full)
		}
		for _, n := range []int{1, 2, 3} {
			t.Run(fmt.Sprintf("split after %d byte(s)", n), func(t *testing.T) {
				review23ExpectRetryToTXT(t, "audio/L16", full[:idx+n], full)
			})
		}
	})

	t.Run("GBK split in second channel name keeps complete first entry", func(t *testing.T) {
		full, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("新闻中央人民广播电台综合经济科技纪录教育频道,https://one.test/live\n电视综合频道, 　https://two.test/live\n"))
		if err != nil {
			t.Fatalf("encode GBK playlist: %v", err)
		}
		split := bytes.LastIndex(full, []byte{0xCA, 0xD3})
		if split < 0 {
			t.Fatal("GBK fixture has no 视 (CA D3)")
		}
		if nl := bytes.Index(full, []byte("\n")); nl < 0 || split <= nl {
			t.Fatalf("fixture split at %d is not inside the second line (first newline at %d): % x", split, nl, full)
		}
		part := full[:split+1]
		review23ExpectRetryToTXT(t, "audio/L16", part, full)
	})

	t.Run("binary tail with dangling GBK lead stays raw media", func(t *testing.T) {
		part := []byte("PCM, \x81\xA1")
		srv, ranged, fullHits := review23Serve(t, "audio/L16", part, 131072, nil, http.StatusServiceUnavailable)
		sniffer := NewPlaylistSniffer(srv.Client())
		for range 2 {
			out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind != SniffOutcomeSingleStream || !out.Cacheable {
				t.Fatalf("binary dangling GBK lead = %+v, want a cacheable raw-media single stream", out)
			}
		}
		if ranged.Load() != 1 || fullHits.Load() != 0 {
			t.Fatalf("hits = (ranged=%d, full=%d), want (1, 0): no full-GET retry", ranged.Load(), fullHits.Load())
		}
	})
}

func review23ExpectRetryToTXT(t *testing.T, ct string, part, full []byte) {
	t.Helper()
	srv, ranged, fullHits := review23Serve(t, ct, part, len(full), full, 0)
	out := review23Sniff(t, srv)
	if out.Kind != SniffOutcomePlaylist || !out.Cacheable || !strings.Contains(out.Detail, "TXT") {
		t.Fatalf("split GBK prefix = %+v, want a cacheable TXT playlist after the full GET", out)
	}
	if ranged.Load() != 1 || fullHits.Load() != 1 {
		t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", ranged.Load(), fullHits.Load())
	}
}

// TestWave5LaneW53Review23DanglingLeadRejectsPreviousLineEntries is the P3
// regression for the dangling 0xA1 heuristic accepting a comma on a previous
// physical line or inside a comment line: `#x,\xA1` and `X,\n \xA1` under
// audio/L16 must stay cacheable raw media instead of retrying (and caching a
// 503 rejection). A real dangling GBK ideographic space after a TXT separator
// must still retry to the full TXT playlist.
func TestWave5LaneW53Review23DanglingLeadRejectsPreviousLineEntries(t *testing.T) {
	for _, tc := range []struct {
		name string
		part []byte
	}{
		{"comment line", []byte("#x,\xA1")},
		{"comma on previous line", []byte("X,\n \xA1")},
	} {
		t.Run(tc.name+" stays raw media", func(t *testing.T) {
			srv, ranged, fullHits := review23Serve(t, "audio/L16", tc.part, 131072, nil, http.StatusServiceUnavailable)
			sniffer := NewPlaylistSniffer(srv.Client())
			for range 2 {
				out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
				if out.Kind != SniffOutcomeSingleStream || !out.Cacheable || out.Detail != "媒体流" {
					t.Fatalf("%s = %+v, want a cacheable raw-media single stream", tc.name, out)
				}
			}
			if ranged.Load() != 1 || fullHits.Load() != 0 {
				t.Fatalf("hits = (ranged=%d, full=%d), want (1, 0): no full-GET retry", ranged.Load(), fullHits.Load())
			}
		})
	}

	t.Run("real dangling ideographic space still retries to TXT", func(t *testing.T) {
		full, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("新闻中央电视台卫视综合经济科技纪录教育,　https://fixture.test/live\n"))
		if err != nil {
			t.Fatalf("encode GBK playlist: %v", err)
		}
		split := bytes.Index(full, []byte{0xA1, 0xA1})
		if split < 0 {
			t.Fatal("GBK fixture has no ideographic space (A1 A1)")
		}
		part := full[:split+1]
		if part[len(part)-1] != 0xA1 || part[len(part)-2] != ',' {
			t.Fatalf("fixture split ends with % x, want the comma before A1 A1", part[len(part)-3:])
		}
		review23ExpectRetryToTXT(t, "audio/L16", part, full)
	})
}

// TestWave5LaneW53Review23LossyUTF8BOMSignaturesStayRawMedia is the P3
// regression for a UTF-8 BOM followed by an invalid 0xFF byte that the decoder
// drops, manufacturing an HTML, JSON, or M3U signature out of raw PCM under
// audio/L16. Body signatures must require reliable text before overriding a
// raw-media MIME type, while the same valid signatures under audio/L16 and the
// existing text/plain behavior keep their classifications.
func TestWave5LaneW53Review23LossyUTF8BOMSignaturesStayRawMedia(t *testing.T) {
	bom := []byte{0xEF, 0xBB, 0xBF}

	raww := func(tail string) []byte {
		return append(append([]byte(nil), bom...), []byte(tail)...)
	}

	for _, tc := range []struct {
		name string
		part []byte
	}{
		{"lossy HTML", raww("<HT\xFFML>\n")},
		{"lossy JSON", raww("[{\xFF\"error\":\"blocked\"}]\n")},
		{"lossy M3U", raww("#EX\xFFTM3U\n#EXTINF:-1,CCTV1\nhttps://x.test/live.m3u8\n")},
	} {
		t.Run(tc.name+" 206 stays raw media", func(t *testing.T) {
			srv, ranged, fullHits := review23Serve(t, "audio/L16", tc.part, len(tc.part), nil, 0)
			out := review23Sniff(t, srv)
			if out.Kind != SniffOutcomeSingleStream || !out.Cacheable || out.Detail != "媒体流" {
				t.Fatalf("%s = %+v, want a cacheable raw-media single stream", tc.name, out)
			}
			if ranged.Load() != 1 || fullHits.Load() != 0 {
				t.Fatalf("hits = (ranged=%d, full=%d), want (1, 0)", ranged.Load(), fullHits.Load())
			}
		})
	}

	for _, tc := range []struct {
		name   string
		part   []byte
		kind   SniffOutcomeKind
		detail string
	}{
		{"valid HTML under audio/L16", []byte("<html><body>x</body></html>"), SniffOutcomeRejected, "HTML"},
		{"valid JSON under audio/L16", []byte("[{\"error\":\"blocked\"}]"), SniffOutcomeRejected, "JSON"},
		{"valid M3U under audio/L16", []byte("#EXTM3U\n#EXTINF:-1,CCTV1\nhttps://x.test/live.m3u8\n"), SniffOutcomePlaylist, "M3U"},
		{"valid TXT under audio/L16", []byte("新闻,https://x.test/live\n"), SniffOutcomePlaylist, "TXT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, ranged, fullHits := review23Serve(t, "audio/L16", tc.part, len(tc.part), nil, 0)
			out := review23Sniff(t, srv)
			if out.Kind != tc.kind || !out.Cacheable || !strings.Contains(out.Detail, tc.detail) {
				t.Fatalf("%s = %+v, want cacheable %s with detail containing %q", tc.name, out, tc.kind, tc.detail)
			}
			if ranged.Load() != 1 || fullHits.Load() != 0 {
				t.Fatalf("hits = (ranged=%d, full=%d), want (1, 0)", ranged.Load(), fullHits.Load())
			}
		})
	}

	t.Run("text/plain keeps the existing lossy M3U classification", func(t *testing.T) {
		part := raww("#EX\xFFTM3U\n#EXTINF:-1,CCTV1\nhttps://x.test/live.m3u8\n")
		srv, ranged, fullHits := review23Serve(t, "text/plain", part, len(part), nil, 0)
		out := review23Sniff(t, srv)
		if out.Kind != SniffOutcomePlaylist || !out.Cacheable || !strings.Contains(out.Detail, "M3U") {
			t.Fatalf("text/plain lossy M3U = %+v, want the existing cacheable M3U classification", out)
		}
		if ranged.Load() != 1 || fullHits.Load() != 0 {
			t.Fatalf("hits = (ranged=%d, full=%d), want (1, 0)", ranged.Load(), fullHits.Load())
		}
	})
}
