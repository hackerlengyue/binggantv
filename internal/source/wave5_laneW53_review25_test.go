package source

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// TestWave5LaneW53Review25BOMLessTrailingIncompleteUTF8CompleteBody is the P3
// regression for a complete BOM-less body whose only non-UTF-8 bytes are a
// truncated multi-byte sequence at the very end (e.g. "News,https://…\n" plus a
// dangling 0xC2). The playlist decoder's ISO-8859-1/Windows-1252 fallback turns
// the dangling lead byte into a printable character and used to bless the
// malformed tail as a reliable TXT line, so ClassifyPrefix and both complete
// response shapes cached a playlist under audio/L16.
func TestWave5LaneW53Review25BOMLessTrailingIncompleteUTF8CompleteBody(t *testing.T) {
	base := []byte("News,https://example.test/live\n")
	for _, tc := range []struct {
		name string
		tail []byte
	}{
		{"truncated 2-byte lead", []byte{0xC2}},
		{"truncated 3-byte lead", []byte{0xE2, 0x82}},
		{"truncated 4-byte lead", []byte{0xF0, 0x90, 0x8D}},
	} {
		body := append(append([]byte(nil), base...), tc.tail...)
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyPrefix("audio/L16", body); got.Kind != SniffOutcomeSingleStream || !got.Cacheable {
				t.Fatalf("ClassifyPrefix = %+v, want a cacheable raw-media single stream", got)
			}
			for _, mode := range []string{"200", "whole206"} {
				t.Run(mode, func(t *testing.T) {
					var hits atomic.Int32
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						hits.Add(1)
						w.Header().Set("Content-Type", "audio/L16")
						if mode == "whole206" && r.Header.Get("Range") != "" {
							w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(body)-1, len(body)))
							w.WriteHeader(http.StatusPartialContent)
							_, _ = w.Write(body)
							return
						}
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write(body)
					}))
					t.Cleanup(srv.Close)

					sniffer := NewPlaylistSniffer(srv.Client())
					for range 2 {
						out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
						if out.Kind != SniffOutcomeSingleStream || !out.Cacheable {
							t.Fatalf("%s = %+v, want a cacheable raw-media single stream", mode, out)
						}
					}
					if got := hits.Load(); got != 1 {
						t.Fatalf("hits = %d, want 1 (the raw-media fallback must be cacheable)", got)
					}
				})
			}
		})
	}
}

// TestWave5LaneW53Review25GenuineLegacyPlaylistsRemainReliable ensures the
// trailing-truncated-UTF-8 rejection does not turn real Latin-1 or GBK channel
// lists into raw media.
func TestWave5LaneW53Review25GenuineLegacyPlaylistsRemainReliable(t *testing.T) {
	latin1 := append([]byte("Caf\xE9 T\xE9l\xE9"), []byte(",https://example.test/live\n")...)
	if got := ClassifyPrefix("audio/L16", latin1); got.Kind != SniffOutcomePlaylist || !got.Cacheable {
		t.Fatalf("Latin-1 playlist = %+v, want a cacheable playlist", got)
	}

	gbk, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("新闻中央电视台,https://example.test/live\n"))
	if err != nil {
		t.Fatalf("encode GBK playlist: %v", err)
	}
	if got := ClassifyPrefix("audio/L16", gbk); got.Kind != SniffOutcomePlaylist || !got.Cacheable {
		t.Fatalf("GBK playlist = %+v, want a cacheable playlist", got)
	}
}

// TestWave5LaneW53Review25ExactCapCompleteBodyStrictDecode is the P3 regression
// for an exact-cap (64 KiB) chunked or gzip 200 whose body is complete but ends
// with a truncated UTF-8 sequence. The decisive TXT line used to skip the EOF
// probe, leaving the partial decode (which tolerates the split rune) in effect
// and caching a playlist. The probe must prove EOF and revalidate strictly.
func TestWave5LaneW53Review25ExactCapCompleteBodyStrictDecode(t *testing.T) {
	head := append([]byte{0xEF, 0xBB, 0xBF}, []byte("News,https://example.test/live\n")...)
	body := append([]byte(nil), head...)
	body = append(body, bytes.Repeat([]byte{' '}, maxSniffPrefixBytes-len(head)-1)...)
	body = append(body, 0xC2)
	if len(body) != maxSniffPrefixBytes {
		t.Fatalf("fixture body = %d bytes, want exactly %d", len(body), maxSniffPrefixBytes)
	}

	for _, mode := range []string{"chunked", "gzip"} {
		t.Run(mode, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "audio/L16")
				switch mode {
				case "chunked":
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					_, _ = w.Write(body)
				case "gzip":
					w.Header().Set("Content-Encoding", "gzip")
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					gz := gzip.NewWriter(w)
					if _, err := gz.Write(body); err != nil {
						t.Errorf("write gzip body: %v", err)
					}
					if err := gz.Close(); err != nil {
						t.Errorf("close gzip body: %v", err)
					}
				}
			}))
			t.Cleanup(srv.Close)

			sniffer := NewPlaylistSniffer(srv.Client())
			for range 2 {
				out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
				if out.Kind != SniffOutcomeSingleStream || !out.Cacheable {
					t.Fatalf("%s exact-cap 200 = %+v, want a cacheable raw-media single stream", mode, out)
				}
			}
			if got := hits.Load(); got != 1 {
				t.Fatalf("hits = %d, want 1 (the strict decode must be cacheable)", got)
			}
		})
	}

	t.Run("live open exact-cap stream with strict-valid prefix is not probed", func(t *testing.T) {
		// The strict decode already accepts this prefix, so a decisive TXT line
		// must not trigger the EOF probe: an open live stream would block it.
		live := append([]byte(nil), []byte("News,https://example.test/live\n")...)
		live = append(live, bytes.Repeat([]byte{' '}, maxSniffPrefixBytes-len(live))...)
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/L16")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			_, _ = w.Write(live)
			w.(http.Flusher).Flush()
			<-release
		}))
		t.Cleanup(func() {
			close(release)
			srv.Close()
		})

		client := srv.Client()
		client.Timeout = 2 * time.Second
		out := NewPlaylistSniffer(client).Sniff(t.Context(), srv.URL, nil, "")
		if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
			t.Fatalf("live exact-cap stream = %+v, want a cacheable TXT playlist without an EOF probe", out)
		}
	})
}

// TestWave5LaneW53Review25PartialUTF16BEOrphanLowSurrogate is the P3 regression
// for a partial UTF-16BE 206 whose odd trailing byte is 0xDC..0xDF: it can only
// be the high byte of an unpaired low surrogate, so no continuation can make it
// valid text. A trailing 0xD8..0xDB is still tolerated because a low surrogate
// may follow, and the LE equivalent is unaffected.
func TestWave5LaneW53Review25PartialUTF16BEOrphanLowSurrogate(t *testing.T) {
	encodeUTF16 := func(s string, le bool) []byte {
		var out []byte
		if le {
			out = append(out, 0xFF, 0xFE)
		} else {
			out = append(out, 0xFE, 0xFF)
		}
		for _, r := range s {
			u := uint16(r)
			if le {
				out = append(out, byte(u), byte(u>>8))
			} else {
				out = append(out, byte(u>>8), byte(u))
			}
		}
		return out
	}
	const text = "News,https://example.test/live\n"

	serve := func(t *testing.T, part []byte) *PlaylistSniffer {
		t.Helper()
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "audio/L16")
			if r.Header.Get("Range") != "" {
				// Declared total is one byte longer than the window, so the
				// sniffer treats the read as partial.
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(part)-1, len(part)+1))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(part)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(srv.Close)
		sniffer := NewPlaylistSniffer(srv.Client())
		out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
		if out.Kind != SniffOutcomeSingleStream || !out.Cacheable {
			t.Fatalf("partial UTF-16BE tail = %+v, want a cacheable raw-media single stream", out)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("hits = %d, want 1 (no full-GET retry)", got)
		}
		// The cache must serve the second probe without another request.
		if again := sniffer.Sniff(t.Context(), srv.URL, nil, ""); again != out {
			t.Fatalf("cached outcome = %+v, want %+v", again, out)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("hits after cached probe = %d, want 1", got)
		}
		return sniffer
	}

	for _, tail := range []byte{0xDC, 0xDD, 0xDE, 0xDF} {
		t.Run(fmt.Sprintf("utf16be_orphan_low_surrogate_%02X", tail), func(t *testing.T) {
			part := append(encodeUTF16(text, false), tail)
			serve(t, part)
		})
	}

	for _, tail := range []byte{0xD8, 0xD9, 0xDA, 0xDB} {
		t.Run(fmt.Sprintf("utf16be_high_surrogate_lead_%02X_stays_valid", tail), func(t *testing.T) {
			part := append(encodeUTF16(text, false), tail)
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "audio/L16")
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(part)-1, len(part)+1))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(part)
			}))
			t.Cleanup(srv.Close)
			sniffer := NewPlaylistSniffer(srv.Client())
			out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
				t.Fatalf("partial UTF-16BE high-surrogate lead = %+v, want a cacheable TXT playlist", out)
			}
			if got := hits.Load(); got != 1 {
				t.Fatalf("hits = %d, want 1", got)
			}
		})
	}

	t.Run("utf16le_odd_tail_remains_tolerated", func(t *testing.T) {
		part := append(encodeUTF16(text, true), 0xDC)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "audio/L16")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(part)-1, len(part)+1))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(part)
		}))
		t.Cleanup(srv.Close)
		sniffer := NewPlaylistSniffer(srv.Client())
		out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
		if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
			t.Fatalf("partial UTF-16LE odd tail = %+v, want a cacheable TXT playlist", out)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("hits = %d, want 1", got)
		}
	})
}

// TestWave5LaneW53Review25PartialJSONLikeTXTCut is the P3 regression for a
// single-line 206 cut inside a JSON-like TXT label (`[{"tag":"HD","label":"Ea`)
// whose full body continues into `st"}],https://…`. Both audio/L16 and
// text/plain used to cache a JSON rejection with zero full GETs.
func TestWave5LaneW53Review25PartialJSONLikeTXTCut(t *testing.T) {
	const part = `[{"tag":"HD","label":"Ea`
	const full = `[{"tag":"HD","label":"East"}],https://example.test/live` + "\n"

	for _, ct := range []string{"audio/L16", "text/plain"} {
		t.Run(ct, func(t *testing.T) {
			var rangedHits, fullHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", ct)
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

			out := NewPlaylistSniffer(srv.Client()).Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind != SniffOutcomePlaylist || !out.Cacheable || !strings.Contains(out.Detail, "TXT") {
				t.Fatalf("%s partial JSON-like label = %+v, want a cacheable TXT playlist after the full GET", ct, out)
			}
			if rangedHits.Load() != 1 || fullHits.Load() != 1 {
				t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
			}
		})
	}
}

// TestWave5LaneW53Review25JSONRetryGuardsPreserved verifies the JSON retry fix
// keeps the existing decisive rejections: a 206 cut inside an array-level string
// after a complete object, a multi-line truncated JSON array, a capped 200, and
// a closed JSON array followed by a newline all stay cacheable JSON rejections.
func TestWave5LaneW53Review25JSONRetryGuardsPreserved(t *testing.T) {
	cases := []struct {
		name string
		part string
	}{
		{"array-level string cut", `[{"error":"denied"}, "det`},
		{"multi-line truncated array", "[{\"tag\":\"HD\",\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name+" stays a JSON rejection", func(t *testing.T) {
			resp := &http.Response{
				StatusCode: http.StatusPartialContent,
				Header: http.Header{
					"Content-Type":  {"text/plain"},
					"Content-Range": {fmt.Sprintf("bytes 0-%d/256", len(tc.part)-1)},
				},
				ContentLength: int64(len(tc.part)),
				Body:          io.NopCloser(strings.NewReader(tc.part)),
			}
			out, retry := sniffResponseOutcome(resp)
			if out.Kind != SniffOutcomeRejected || !out.Cacheable || retry || !strings.Contains(out.Detail, "JSON") {
				t.Fatalf("%s = (%+v, retry=%v), want a cacheable JSON rejection", tc.name, out, retry)
			}
		})
	}

	t.Run("capped 200 inside an object stays a JSON rejection", func(t *testing.T) {
		body := `[{"tag":"HD","label":"Ea` + strings.Repeat(" ", maxSniffPrefixBytes)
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

	t.Run("closed JSON array with newline stays a JSON rejection", func(t *testing.T) {
		body := "[{\"tag\":\"HD\",\"label\":\"East\"}]\n"
		if got := ClassifyPrefix("text/plain", []byte(body)); got.Kind != SniffOutcomeRejected || !got.Cacheable || !strings.Contains(got.Detail, "JSON") {
			t.Fatalf("closed JSON array = %+v, want a cacheable JSON rejection", got)
		}
	})
}
