package scan

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestWave5HTTPProbeRangeCutoffIsNotEOF covers an HLS response served as a 206
// range that ends at byte 65,535 while the representation continues: the
// unterminated directive at the range boundary must not be confirmed as an HLS
// playlist.
func TestWave5HTTPProbeRangeCutoffIsNotEOF(t *testing.T) {
	const (
		header = "#EXTM3U\n"
		tail   = "#EXT-X-TARGETDURATION" // no terminator: cut by the range
	)
	fillerLen := 65536 - len(header) - len(tail)
	if fillerLen < 2 {
		t.Fatalf("filler length %d", fillerLen)
	}
	body := header + strings.Repeat("x", fillerLen-1) + "\n" + tail
	if len(body) != 65536 {
		t.Fatalf("range body is %d bytes, want 65536", len(body))
	}

	serve := func(contentRange string, payload string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Content-Range", contentRange)
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, payload)
		}))
	}

	// Mid-representation: the pending directive is a range artifact.
	srv := serve("bytes 0-65535/100000", body)
	t.Cleanup(srv.Close)
	if _, err := httpProbeWithClient(t.Context(), srv.Client(), srv.URL, "", nil); !errors.Is(err, errUnsupportedContent) {
		t.Fatalf("range cutoff classified as %v, want unsupported content", err)
	}

	// The same bytes are a complete representation when the range ends at the
	// representation end, so the directive is confirmed.
	srvEnd := serve("bytes 0-65535/65536", body)
	t.Cleanup(srvEnd.Close)
	if _, err := httpProbeWithClient(t.Context(), srvEnd.Client(), srvEnd.URL, "", nil); err != nil {
		t.Fatalf("representation-ending range = %v, want accepted", err)
	}

	// A range that declares more representation but whose body stops short of
	// the declared length must not count as representation EOF either.
	short := checkHTTPMediaWithRange(strings.NewReader(header+tail),
		"application/vnd.apple.mpegurl",
		httpMediaSampleRange{bounded: true, length: int64(len(header)+len(tail)) + 10, atEnd: true})
	if !errors.Is(short, errUnsupportedContent) {
		t.Fatalf("short range body classified as %v, want unsupported content", short)
	}
}

// TestWave5HTTPProbeIPTVHeaderPlaylist covers an attribute-bearing #EXTM3U
// header (the app's own exporter writes url-tvg): a channel list served as
// video/mp2t must be recognized as a playlist and rejected, while an HLS stream
// with the same header is still accepted.
func TestWave5HTTPProbeIPTVHeaderPlaylist(t *testing.T) {
	const (
		channelList = "#EXTM3U url-tvg=\"https://epg.example/guide.xml\" catchup=\"append\"\n" +
			"#EXTINF:-1,Ch\nhttps://example.test/live.m3u8\n"
		hlsList = "#EXTM3U url-tvg=\"https://epg.example/guide.xml\"\n" +
			"#EXT-X-TARGETDURATION:6\n#EXTINF:6,\nseg.ts\n"
	)
	if err := checkHTTPMedia(strings.NewReader(channelList), "video/mp2t"); !errors.Is(err, errUnsupportedContent) {
		t.Fatalf("attribute header channel list = %v, want rejection", err)
	}
	if err := checkHTTPMedia(strings.NewReader(hlsList), "video/mp2t"); err != nil {
		t.Fatalf("attribute header HLS list = %v, want accepted", err)
	}

	// The header may be split across reads at any point.
	parts := []struct{ first, rest string }{
		{"#EXTM3U url-tvg=", "\"https://epg.example/guide.xml\"\n#EXTINF:-1,Ch\nhttps://example.test/live.m3u8\n"},
		{"#EXTM3U url-tvg=\"https://epg.example/gui", "de.xml\"\n#EXTINF:-1,Ch\nhttps://example.test/live.m3u8\n"},
		{"#EXTM3U url-tvg=\"https://epg.example/guide.xml\"", "\n#EXTINF:-1,Ch\nhttps://example.test/live.m3u8\n"},
	}
	for _, tc := range parts {
		body := io.MultiReader(strings.NewReader(tc.first), strings.NewReader(tc.rest))
		if err := checkHTTPMedia(body, "video/mp2t"); !errors.Is(err, errUnsupportedContent) {
			t.Errorf("split attribute header %q+%q = %v, want rejection", tc.first, tc.rest, err)
		}
	}

	// A header whose attributes cannot be parsed still falls back to the MIME
	// type exactly as before.
	if err := checkHTTPMedia(strings.NewReader("#EXTM3U junk\n#EXTINF:-1,Ch\nhttps://example.test/live.m3u8\n"), "video/mp2t"); err != nil {
		t.Fatalf("junk after signature = %v, want MIME fallback", err)
	}
	// A long attribute value cut by the 512-byte window is still a playlist
	// header.
	longHeader := "#EXTM3U url-tvg=\"" + strings.Repeat("a", 600)
	if err := checkHTTPMedia(&eofReader{data: []byte(longHeader + "\n#EXTINF:-1,Ch\nhttps://example.test/live.m3u8\n")}, "video/mp2t"); !errors.Is(err, errUnsupportedContent) {
		t.Fatalf("long attribute header = %v, want rejection", err)
	}
}

// TestWave5HTTPProbePrefixWindowNotEOF covers a first line that only looks like
// "#EXTM3U" inside the 512-byte window while the same line continues with junk:
// the truncated window must not stand for a complete header line at real EOF.
func TestWave5HTTPProbePrefixWindowNotEOF(t *testing.T) {
	// 512 bytes hold "#EXTM3U" plus padding; the header line continues with
	// "junk" beyond the window, so it is not a valid extended M3U header.
	body := "#EXTM3U" + strings.Repeat(" ", 505) + "junk\n"
	if len(body) <= maxPlaylistHeaderSample {
		t.Fatalf("body is %d bytes, want more than the %d-byte window", len(body), maxPlaylistHeaderSample)
	}
	if err := checkHTTPMedia(strings.NewReader(body), "video/mp2t"); err != nil {
		t.Fatalf("junk beyond the header window was ignored: %v", err)
	}

	// The same bytes with the junk inside the window behave identically.
	short := "#EXTM3U" + strings.Repeat(" ", 10) + "junk\n"
	if err := checkHTTPMedia(strings.NewReader(short), "video/mp2t"); err != nil {
		t.Fatalf("junk inside the header window = %v, want MIME fallback", err)
	}
}

// TestWave5HTTPProbeCompleteGzip206HLS covers Finding 4: Content-Range counts
// encoded (wire) bytes per RFC 9110 §14.1.2, so a complete gzip 206 response
// ending in an unterminated HLS directive must be validated against the wire
// byte count before gzip decompression and accepted.
func TestWave5HTTPProbeCompleteGzip206HLS(t *testing.T) {
	gzipBytes := func(t *testing.T, plain string) []byte {
		t.Helper()
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		if _, err := io.WriteString(zw, plain); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	for _, tc := range []struct {
		name string
		tail string
	}{
		{"unterminated EXT-X-TARGETDURATION", "#EXT-X-TARGETDURATION"},
		{"unterminated EXT-X-ENDLIST", "#EXT-X-ENDLIST"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Ensure decoded length differs clearly from compressed wire length.
			plain := "#EXTM3U\n" + strings.Repeat("# comment padding line\n", 40) + tc.tail
			compressed := gzipBytes(t, plain)
			if len(compressed) == len(plain) {
				t.Fatalf("expected compressed (%d) != decoded (%d)", len(compressed), len(plain))
			}

			serve := func(contentRange string) *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					w.Header().Set("Content-Encoding", "gzip")
					w.Header().Set("Content-Range", contentRange)
					w.Header().Set("Content-Length", fmt.Sprintf("%d", len(compressed)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(compressed)
				}))
			}

			// Complete gzip 206 (end+1 == total == wire len) must be accepted.
			srvComplete := serve(fmt.Sprintf("bytes 0-%d/%d", len(compressed)-1, len(compressed)))
			t.Cleanup(srvComplete.Close)
			if _, err := httpProbeWithClient(t.Context(), srvComplete.Client(), srvComplete.URL, "", nil); err != nil {
				t.Fatalf("complete gzip 206 = %v, want accepted", err)
			}

			// Mid-representation gzip 206 must still reject the unterminated directive.
			srvPartial := serve(fmt.Sprintf("bytes 0-%d/%d", len(compressed)-1, len(compressed)+100))
			t.Cleanup(srvPartial.Close)
			if _, err := httpProbeWithClient(t.Context(), srvPartial.Client(), srvPartial.URL, "", nil); !errors.Is(err, errUnsupportedContent) {
				t.Fatalf("mid-representation gzip 206 = %v, want unsupported content", err)
			}
		})
	}
}

// TestWave5HTTPProbeLongHeaderBeyond512Bytes covers Finding 5: headers longer
// than 512 bytes (space padding or attributes past byte 512) must continue
// scanning within the 64 KiB budget until the header line terminates, classifying
// both HLS playlists and IPTV channel lists accurately.
func TestWave5HTTPProbeLongHeaderBeyond512Bytes(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantReject bool
	}{
		{
			name:       "HLS with >512B space padding",
			body:       "#EXTM3U" + strings.Repeat(" ", 600) + "\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\nseg.ts\n",
			wantReject: false,
		},
		{
			name:       "IPTV channel list with >512B space padding",
			body:       "#EXTM3U" + strings.Repeat(" ", 600) + "\n#EXTINF:-1,Ch\nhttp://example.test/live.ts\n",
			wantReject: true,
		},
		{
			name:       "HLS with >512B attribute header",
			body:       "#EXTM3U" + strings.Repeat(" ", 520) + "url-tvg=\"https://epg.example/guide.xml\"\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\nseg.ts\n",
			wantReject: false,
		},
		{
			name:       "IPTV channel list with attribute starting past 512B",
			body:       "#EXTM3U" + strings.Repeat(" ", 520) + "url-tvg=\"https://epg.example/guide.xml\"\n#EXTINF:-1,Ch\nhttp://example.test/live.ts\n",
			wantReject: true,
		},
		{
			name:       "HLS with >512B quoted attribute value",
			body:       "#EXTM3U url-tvg=\"https://epg.example/" + strings.Repeat("a", 600) + ".xml\"\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\nseg.ts\n",
			wantReject: false,
		},
		{
			name:       "IPTV channel list with >512B quoted attribute value",
			body:       "#EXTM3U url-tvg=\"https://epg.example/" + strings.Repeat("a", 600) + ".xml\"\n#EXTINF:-1,Ch\nhttp://example.test/live.ts\n",
			wantReject: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/single-read", func(t *testing.T) {
			err := checkHTTPMedia(strings.NewReader(tc.body), "video/mp2t")
			if got := errors.Is(err, errUnsupportedContent); got != tc.wantReject {
				t.Fatalf("checkHTTPMedia = %v, want rejected=%v", err, tc.wantReject)
			}
		})
		t.Run(tc.name+"/split-at-512", func(t *testing.T) {
			body := io.MultiReader(strings.NewReader(tc.body[:512]), strings.NewReader(tc.body[512:]))
			err := checkHTTPMedia(body, "video/mp2t")
			if got := errors.Is(err, errUnsupportedContent); got != tc.wantReject {
				t.Fatalf("split checkHTTPMedia = %v, want rejected=%v", err, tc.wantReject)
			}
		})
	}
}

// TestWave5HTTPProbeStrictContentRange covers Finding 8: multiple Content-Range
// headers, signed decimals, internal whitespace, and invalid totals must all be
// rejected strictly per RFC 9110 §14.4.
func TestWave5HTTPProbeStrictContentRange(t *testing.T) {
	for _, raw := range []string{
		"",
		"items 0-10/11",
		"bytes +0-10/11",
		"bytes 0-+10/11",
		"bytes 0-10/+11",
		"bytes -1-10/11",
		"bytes  0-10/11",
		"bytes 0 - 10 / 11",
		"bytes 0-10 /11",
		"bytes 0-10/ 11",
		"bytes 0-10/10",
		"bytes 10-5/20",
		"bytes 0-10/abc",
		"bytes 0-10/11 extra",
		"bytes\t0-10/11",
		"\u00a0bytes 0-10/11",
	} {
		if got, ok := parseProbeContentRange(raw); ok {
			t.Errorf("parseProbeContentRange(%q) = (%+v, true), want rejected", raw, got)
		}
	}

	validCases := []struct {
		raw        string
		wantLength int64
		wantAtEnd  bool
	}{
		{"bytes 0-10/11", 11, true},
		{"BYTES 0-10/11", 11, true},
		{" \tbytes 5-10/11\t ", 6, true},
		{"bytes 0-10/100", 11, false},
		{"bytes 0-10/*", 11, false},
	}
	for _, tc := range validCases {
		got, ok := parseProbeContentRange(tc.raw)
		if !ok || !got.bounded || got.length != tc.wantLength || got.atEnd != tc.wantAtEnd {
			t.Errorf("parseProbeContentRange(%q) = (%+v, %v), want length=%d atEnd=%v",
				tc.raw, got, ok, tc.wantLength, tc.wantAtEnd)
		}
	}

	// Multiple Content-Range headers must be treated as unusable (never atEnd).
	resp := &http.Response{
		StatusCode: http.StatusPartialContent,
		Header: http.Header{
			"Content-Range": []string{"bytes 0-10/11", "bytes 0-10/100"},
		},
	}
	r := probeMediaRange(resp)
	if !r.bounded || r.length != -1 || r.atEnd {
		t.Fatalf("multiple Content-Range headers = %+v, want bounded=true length=-1 atEnd=false", r)
	}
}

// TestWave5HTTPProbeChunked206AtExact64KiB covers Finding 9: a complete chunked
// 206 of exactly 65,536 bytes ending in an unterminated #EXT-X-ENDLIST fills
// the 64 KiB sample buffer with err==nil on the final data read, so a bounded
// 1-byte probe read must confirm io.EOF while still rejecting extra bytes or a
// mid-representation cutoff.
func TestWave5HTTPProbeChunked206AtExact64KiB(t *testing.T) {
	const (
		header = "#EXTM3U\n"
		tail   = "#EXT-X-ENDLIST" // unterminated at byte 65,536
	)
	fillerLen := maxHTTPProbeBytes - len(header) - len(tail)
	body := header + strings.Repeat("x", fillerLen-1) + "\n" + tail
	if len(body) != maxHTTPProbeBytes {
		t.Fatalf("body length = %d, want %d", len(body), maxHTTPProbeBytes)
	}

	serveChunked := func(contentRange, payload string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Content-Range", contentRange)
			w.WriteHeader(http.StatusPartialContent)
			flusher, _ := w.(http.Flusher)
			// Write in chunks and flush so Go uses Transfer-Encoding: chunked
			// with no Content-Length header.
			for off := 0; off < len(payload); off += 16384 {
				end := min(off+16384, len(payload))
				_, _ = io.WriteString(w, payload[off:end])
				if flusher != nil {
					flusher.Flush()
				}
			}
		}))
	}

	// Exact 65,536-byte complete chunked 206 must confirm EOF and accept.
	srvComplete := serveChunked("bytes 0-65535/65536", body)
	t.Cleanup(srvComplete.Close)
	if _, err := httpProbeWithClient(t.Context(), srvComplete.Client(), srvComplete.URL, "", nil); err != nil {
		t.Fatalf("complete chunked 206 at 64 KiB = %v, want accepted", err)
	}

	// If an extra byte follows past 65,536 despite Content-Range claiming end,
	// the 1-byte probe must detect it and reject.
	srvExtra := serveChunked("bytes 0-65535/65536", body+"!")
	t.Cleanup(srvExtra.Close)
	if _, err := httpProbeWithClient(t.Context(), srvExtra.Client(), srvExtra.URL, "", nil); !errors.Is(err, errUnsupportedContent) {
		t.Fatalf("chunked 206 with trailing byte = %v, want unsupported content", err)
	}

	// Mid-representation chunked 206 must still reject.
	srvPartial := serveChunked("bytes 0-65535/100000", body)
	t.Cleanup(srvPartial.Close)
	if _, err := httpProbeWithClient(t.Context(), srvPartial.Client(), srvPartial.URL, "", nil); !errors.Is(err, errUnsupportedContent) {
		t.Fatalf("mid-representation chunked 206 = %v, want unsupported content", err)
	}
}
