package source

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// review22MalformedBOMPCM is a raw PCM payload that starts with a UTF-8 BOM so
// the legacy decoder drops the invalid 0xFF byte and exposes a spurious
// "News,https://" TXT signature. It is still raw media, not a playlist.
var review22MalformedBOMPCM = append([]byte{0xEF, 0xBB, 0xBF}, []byte("News,ht\xFFtps://fixture.test/live")...)

// TestWave5LaneW53Review22MalformedBOMRawMediaStaysSingleStream is the P3
// regression for a malformed UTF-8 BOM PCM prefix served as audio/L16: the
// dropped 0xFF byte decoded into a TXT signature, so a 206 triggered a full GET
// (and cached its 503), a newline-terminated 206 cached a TXT playlist, and a
// longer 200 capped at 64 KiB produced an uncacheable rejection. Every case
// must fall back to a cacheable raw-media single stream with no full GET.
func TestWave5LaneW53Review22MalformedBOMRawMediaStaysSingleStream(t *testing.T) {
	for _, tc := range []struct {
		name string
		part []byte
	}{
		{"unterminated 206", append([]byte(nil), review22MalformedBOMPCM...)},
		{"newline-terminated 206", append(append([]byte(nil), review22MalformedBOMPCM...), '\n')},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rangedHits, fullHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "audio/L16")
				if r.Header.Get("Range") != "" {
					rangedHits.Add(1)
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/131072", len(tc.part)-1))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(tc.part)
					return
				}
				fullHits.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			t.Cleanup(srv.Close)

			sniffer := NewPlaylistSniffer(srv.Client())
			for range 2 {
				out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
				if out.Kind != SniffOutcomeSingleStream || !out.Cacheable || out.Detail != "媒体流" {
					t.Fatalf("%s = %+v, want a cacheable raw-media single stream", tc.name, out)
				}
			}
			if rangedHits.Load() != 1 || fullHits.Load() != 0 {
				t.Fatalf("hits = (ranged=%d, full=%d), want (1, 0): no full-GET retry", rangedHits.Load(), fullHits.Load())
			}
		})
	}

	t.Run("64 KiB boundary of a longer 200 audio/L16", func(t *testing.T) {
		body := append(append([]byte(nil), review22MalformedBOMPCM...), bytes.Repeat([]byte{' '}, maxSniffPrefixBytes)...)
		if len(body) <= maxSniffPrefixBytes {
			t.Fatalf("fixture body = %d bytes, want it to exceed the %d-byte sniff cap", len(body), maxSniffPrefixBytes)
		}
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "audio/L16")
			_, _ = w.Write(body)
		}))
		t.Cleanup(srv.Close)

		sniffer := NewPlaylistSniffer(srv.Client())
		for range 2 {
			out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind != SniffOutcomeSingleStream || !out.Cacheable {
				t.Fatalf("capped malformed PCM = %+v, want a cacheable raw-media single stream", out)
			}
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("hits = %d, want 1 (the raw-media fallback must be cacheable)", got)
		}
	})
}

// TestWave5LaneW53Review22SplitGBKIdeographicSpaceRetriesToTXT is the P3
// regression for a 206 audio/L16 range cut between the two bytes of a GBK
// ideographic space (A1 A1) right after a TXT separator: the visible tail
// "name," classified as a raw-media single stream with zero full GETs even
// though the full body is a TXT playlist.
func TestWave5LaneW53Review22SplitGBKIdeographicSpaceRetriesToTXT(t *testing.T) {
	const playlistText = "新闻中央电视台卫视综合经济科技纪录教育,　https://example.test/live\n"
	full, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte(playlistText))
	if err != nil {
		t.Fatalf("encode GBK playlist: %v", err)
	}
	split := bytes.Index(full, []byte{0xA1, 0xA1})
	if split < 0 {
		t.Fatal("GBK fixture has no A1 A1 ideographic space")
	}
	part := full[:split+1]
	// The split must end on the dangling lead byte right after the ASCII comma
	// separator (the comma is the byte before the A1 A1 pair).
	if part[len(part)-1] != 0xA1 || part[len(part)-2] != ',' {
		t.Fatalf("fixture split ends with % x, want the ASCII comma before A1 A1", part[len(part)-3:])
	}

	var rangedHits, fullHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/L16")
		if r.Header.Get("Range") != "" {
			rangedHits.Add(1)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(part)-1, len(full)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(part)
			return
		}
		fullHits.Add(1)
		_, _ = w.Write(full)
	}))
	t.Cleanup(srv.Close)

	sniffer := NewPlaylistSniffer(srv.Client())
	out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
	if out.Kind != SniffOutcomePlaylist || !out.Cacheable || !strings.Contains(out.Detail, "TXT") {
		t.Fatalf("split GBK ideographic space = %+v, want a cacheable TXT playlist after the full GET", out)
	}
	if rangedHits.Load() != 1 || fullHits.Load() != 1 {
		t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
	}
}

// TestWave5LaneW53Review22DanglingGBKLeadOnBinaryStaysRawMedia verifies the
// split-GBK tentativeness does not catch malformed non-text binary bytes: a
// dangling 0xA1 after bytes that do not decode cleanly as GBK text stays a
// cacheable raw-media single stream with no full GET.
func TestWave5LaneW53Review22DanglingGBKLeadOnBinaryStaysRawMedia(t *testing.T) {
	part := []byte("PCM, \x81\xA1")
	var rangedHits, fullHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/L16")
		if r.Header.Get("Range") != "" {
			rangedHits.Add(1)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/131072", len(part)-1))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(part)
			return
		}
		fullHits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)

	sniffer := NewPlaylistSniffer(srv.Client())
	for range 2 {
		out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
		if out.Kind != SniffOutcomeSingleStream || !out.Cacheable {
			t.Fatalf("dangling 0xA1 on binary bytes = %+v, want a cacheable raw-media single stream", out)
		}
	}
	if rangedHits.Load() != 1 || fullHits.Load() != 0 {
		t.Fatalf("hits = (ranged=%d, full=%d), want (1, 0): no full-GET retry", rangedHits.Load(), fullHits.Load())
	}
}

// TestWave5LaneW53Review22JSONTokenBoundaryInsideObjectRetriesToTXT is the P3
// regression for a single-line 206 that ends cleanly after a complete JSON
// string value inside an object (`[{"tag":"HD"`): encoding/json reports a clean
// io.EOF at depth 2, and the old depth-1-only check cached a JSON rejection
// with zero full GETs although the full body is a TXT line starting with a
// bracketed label.
func TestWave5LaneW53Review22JSONTokenBoundaryInsideObjectRetriesToTXT(t *testing.T) {
	part := `[{"tag":"HD"`
	full := part + `}],https://fixture.test/live` + "\n"
	var rangedHits, fullHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		if r.Header.Get("Range") != "" {
			rangedHits.Add(1)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(part)-1, len(full)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, part)
			return
		}
		fullHits.Add(1)
		_, _ = io.WriteString(w, full)
	}))
	t.Cleanup(srv.Close)

	sniffer := NewPlaylistSniffer(srv.Client())
	out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
	if out.Kind != SniffOutcomePlaylist || !out.Cacheable || !strings.Contains(out.Detail, "TXT") {
		t.Fatalf("206 JSON token boundary = %+v, want a cacheable TXT playlist after the full GET", out)
	}
	if rangedHits.Load() != 1 || fullHits.Load() != 1 {
		t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
	}
}

// TestWave5LaneW53Review22JSONRetryGuardsPreserved verifies the JSON retry fix
// keeps the existing decisive outcomes: a capped 200 (partial=false) stays a
// cacheable JSON rejection, and a 206 cut inside a JSON string
// (io.ErrUnexpectedEOF) also stays a cacheable JSON rejection.
func TestWave5LaneW53Review22JSONRetryGuardsPreserved(t *testing.T) {
	t.Run("capped 200 stays a JSON rejection", func(t *testing.T) {
		body := `[{"error":"blocked"` + strings.Repeat(" ", maxSniffPrefixBytes)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(srv.Close)

		sniffer := NewPlaylistSniffer(srv.Client())
		for range 2 {
			out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind != SniffOutcomeRejected || !out.Cacheable || !strings.Contains(out.Detail, "JSON") {
				t.Fatalf("capped 200 = %+v, want a cacheable JSON rejection", out)
			}
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("hits = %d, want 1 (the rejection must be cached)", got)
		}
	})

	t.Run("206 io.ErrUnexpectedEOF stays a JSON rejection", func(t *testing.T) {
		part := `[{"error":"denied"}, "det`
		resp := &http.Response{
			StatusCode: http.StatusPartialContent,
			Header: http.Header{
				"Content-Type":  {"text/plain"},
				"Content-Range": {fmt.Sprintf("bytes 0-%d/256", len(part)-1)},
			},
			ContentLength: int64(len(part)),
			Body:          io.NopCloser(strings.NewReader(part)),
		}
		out, retry := sniffResponseOutcome(resp)
		if out.Kind != SniffOutcomeRejected || !out.Cacheable || retry || !strings.Contains(out.Detail, "JSON") {
			t.Fatalf("206 incomplete JSON string = (%+v, retry=%v), want a cacheable JSON rejection", out, retry)
		}
	})
}
