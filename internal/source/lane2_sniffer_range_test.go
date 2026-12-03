package source

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const sniffPlaylistBody = "#EXTM3U\n#EXTINF:-1,News\nhttps://example.com/news\n"

// gzipTruncatedHeader is a valid gzip header with no deflate payload, so
// decoding starts cleanly but the stream ends before any output.
var gzipTruncatedHeader = []byte{0x1f, 0x8b, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xff}

type sniffRangeServer struct {
	mu     sync.Mutex
	ranges []string
	srv    *httptest.Server
}

func newSniffRangeServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, ranged bool)) *sniffRangeServer {
	t.Helper()
	s := &sniffRangeServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ranged := r.Header.Get("Range") != ""
		s.mu.Lock()
		s.ranges = append(s.ranges, r.Header.Get("Range"))
		s.mu.Unlock()
		handler(w, r, ranged)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *sniffRangeServer) recorded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ranges...)
}

func TestSnifferRetries416WithoutRange(t *testing.T) {
	server := newSniffRangeServer(t, func(w http.ResponseWriter, _ *http.Request, ranged bool) {
		if ranged {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		_, _ = io.WriteString(w, sniffPlaylistBody)
	})
	sniffer := NewPlaylistSniffer(server.srv.Client())
	out := sniffer.Sniff(t.Context(), server.srv.URL, nil, "")
	if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
		t.Fatalf("outcome = %+v", out)
	}
	// A deterministic outcome is cached, so the second call makes no request.
	if again := sniffer.Sniff(t.Context(), server.srv.URL, nil, ""); again != out {
		t.Fatalf("cached outcome = %+v, want %+v", again, out)
	}
	ranges := server.recorded()
	if len(ranges) != 2 {
		t.Fatalf("requests = %d (%v), want 2", len(ranges), ranges)
	}
	if ranges[0] == "" || ranges[1] != "" {
		t.Fatalf("range headers = %v, want a ranged request followed by a plain one", ranges)
	}
}

func TestSnifferPreservesExplicitRange(t *testing.T) {
	server := newSniffRangeServer(t, func(w http.ResponseWriter, _ *http.Request, _ bool) {
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
	})
	sniffer := NewPlaylistSniffer(server.srv.Client())
	out := sniffer.Sniff(t.Context(), server.srv.URL, map[string]string{"Range": "bytes=0-9"}, "")
	if out.Kind != SniffOutcomeRejected || out.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("outcome = %+v", out)
	}
	ranges := server.recorded()
	if len(ranges) != 1 || ranges[0] != "bytes=0-9" {
		t.Fatalf("range headers = %v, want exactly the caller's Range", ranges)
	}
}

func TestSnifferDoesNotCacheInconclusivePartialM3U(t *testing.T) {
	const (
		m3uHeader = "#EXTM3U\n"
		full      = m3uHeader + "#EXT-X-TARGETDURATION:8\n#EXTINF:8,\nsegment.ts\n"
	)
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit range %t", explicit), func(t *testing.T) {
			server := newSniffRangeServer(t, func(w http.ResponseWriter, _ *http.Request, ranged bool) {
				if ranged {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(m3uHeader)-1, len(full)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.WriteString(w, m3uHeader)
					return
				}
				_, _ = io.WriteString(w, full)
			})
			sniffer := NewPlaylistSniffer(server.srv.Client())
			var headers map[string]string
			wantKind, wantCacheable := SniffOutcomeSingleStream, true
			wantRanges := []string{"bytes=0-65535", ""}
			if explicit {
				headers = map[string]string{"Range": "bytes=0-7"}
				wantKind, wantCacheable = SniffOutcomeRejected, false
				wantRanges = []string{"bytes=0-7", "bytes=0-7"}
			}
			for range 2 {
				got := sniffer.Sniff(t.Context(), server.srv.URL, headers, "")
				if got.Kind != wantKind || got.Cacheable != wantCacheable {
					t.Fatalf("classification = %+v, want %s (cacheable %t)", got, wantKind, wantCacheable)
				}
			}
			if got := server.recorded(); !slices.Equal(got, wantRanges) {
				t.Fatalf("requests carried ranges %q, want %q", got, wantRanges)
			}
		})
	}
}

func TestSnifferRetriesTruncatedRangedGzip(t *testing.T) {
	server := newSniffRangeServer(t, func(w http.ResponseWriter, _ *http.Request, ranged bool) {
		if !ranged {
			_, _ = io.WriteString(w, sniffPlaylistBody)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(gzipTruncatedHeader)-1, len(gzipTruncatedHeader)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(gzipTruncatedHeader)
	})
	sniffer := NewPlaylistSniffer(server.srv.Client())
	out := sniffer.Sniff(t.Context(), server.srv.URL, nil, "")
	if out.Kind != SniffOutcomePlaylist {
		t.Fatalf("outcome = %+v, want playlist after the full-body retry", out)
	}
	ranges := server.recorded()
	if len(ranges) != 2 || ranges[0] == "" || ranges[1] != "" {
		t.Fatalf("range headers = %v, want a ranged request followed by a plain one", ranges)
	}
}

func TestSnifferRetriesRangedGzipDecodeFailure(t *testing.T) {
	server := newSniffRangeServer(t, func(w http.ResponseWriter, _ *http.Request, ranged bool) {
		if !ranged {
			_, _ = io.WriteString(w, sniffPlaylistBody)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "not gzip")
	})
	sniffer := NewPlaylistSniffer(server.srv.Client())
	out := sniffer.Sniff(t.Context(), server.srv.URL, nil, "")
	if out.Kind != SniffOutcomePlaylist {
		t.Fatalf("outcome = %+v, want playlist after the full-body retry", out)
	}
	ranges := server.recorded()
	if len(ranges) != 2 || ranges[0] == "" || ranges[1] != "" {
		t.Fatalf("range headers = %v, want a ranged request followed by a plain one", ranges)
	}
}

// TestSnifferRetryTransportErrorDoesNotPanic covers the retry path where the
// first (ranged) request is answered with 416 but the unranged retry fails at
// the transport. The failed retry must not leave a nil response behind for the
// deferred cleanup or the next loop iteration to dereference.
func TestSnifferRetryTransportErrorDoesNotPanic(t *testing.T) {
	var mu sync.Mutex
	var ranges []string
	client := &http.Client{Transport: wave6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		ranges = append(ranges, req.Header.Get("Range"))
		mu.Unlock()
		if req.Header.Get("Range") != "" {
			return &http.Response{
				StatusCode: http.StatusRequestedRangeNotSatisfiable,
				Status:     "416 Requested Range Not Satisfiable",
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}
		return nil, errors.New("transport failure")
	})}
	sniffer := NewPlaylistSniffer(client)
	out := sniffer.Sniff(t.Context(), "http://playlist.example/list.m3u", nil, "")
	if out.Kind != SniffOutcomeRejected || out.Cacheable || out.StatusCode != 0 {
		t.Fatalf("outcome = %+v, want an uncacheable request failure", out)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ranges) != 2 || ranges[0] == "" || ranges[1] != "" {
		t.Fatalf("range headers = %v, want a ranged request followed by a plain retry", ranges)
	}
}

// TestSnifferCacheSeparatesExplicitAndSyntheticRange verifies that a caller's
// explicit Range never shares a cache entry with the Range the sniffer adds
// itself, even when both header values are identical: only the synthetic one
// may be retried without Range, so their outcomes can legitimately differ.
func TestSnifferCacheSeparatesExplicitAndSyntheticRange(t *testing.T) {
	const syntheticRange = "bytes=0-65535"
	for _, tc := range []struct {
		name       string
		first      map[string]string
		second     map[string]string
		wantFirst  SniffOutcomeKind
		wantSecond SniffOutcomeKind
		wantRanges []string
	}{
		{
			name:       "omitted then explicit",
			first:      nil,
			second:     map[string]string{"Range": syntheticRange},
			wantFirst:  SniffOutcomePlaylist,
			wantSecond: SniffOutcomeRejected,
			wantRanges: []string{syntheticRange, "", syntheticRange},
		},
		{
			name:       "explicit then omitted",
			first:      map[string]string{"Range": syntheticRange},
			second:     nil,
			wantFirst:  SniffOutcomeRejected,
			wantSecond: SniffOutcomePlaylist,
			wantRanges: []string{syntheticRange, syntheticRange, ""},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newSniffRangeServer(t, func(w http.ResponseWriter, _ *http.Request, ranged bool) {
				if ranged {
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				_, _ = io.WriteString(w, sniffPlaylistBody)
			})
			sniffer := NewPlaylistSniffer(server.srv.Client())
			first := sniffer.Sniff(t.Context(), server.srv.URL, tc.first, "")
			if first.Kind != tc.wantFirst {
				t.Fatalf("first outcome = %+v, want kind %s", first, tc.wantFirst)
			}
			second := sniffer.Sniff(t.Context(), server.srv.URL, tc.second, "")
			if second.Kind != tc.wantSecond {
				t.Fatalf("second outcome = %+v, want kind %s (outcome leaked across request policies)", second, tc.wantSecond)
			}
			if got := server.recorded(); !slices.Equal(got, tc.wantRanges) {
				t.Fatalf("range headers = %v, want %v", got, tc.wantRanges)
			}
		})
	}
}

// TestSniffHeaderScopeDigestSeparatesPolicyFromCallerSniffRangeHeader proves a
// caller header literally named "Sniff-Range" cannot impersonate the retry
// policy marker. While the marker was appended to the sorted header lines, these
// two maps hashed identically even though one request may retry without Range
// and the other must not: the caller's "explicit" line plus the synthetic policy
// line formed the same multiset as the caller's "synthetic" line plus the
// explicit policy line.
func TestSniffHeaderScopeDigestSeparatesPolicyFromCallerSniffRangeHeader(t *testing.T) {
	const syntheticRange = "bytes=0-65535"
	callerMimicsMarker := sniffHeaderScopeDigest(map[string]string{
		"Sniff-Range": "explicit",
	}, "")
	callerMimicsPolicy := sniffHeaderScopeDigest(map[string]string{
		"Range":       syntheticRange,
		"Sniff-Range": "synthetic",
	}, "")
	if callerMimicsMarker == callerMimicsPolicy {
		t.Fatal("caller Sniff-Range header collided with the sniffer retry policy in the cache digest")
	}
}

// truncatedGzipStream builds a gzip stream that decodes payload and then ends
// without a final block or trailer, so readers see the payload followed by
// io.ErrUnexpectedEOF.
func truncatedGzipStream(t *testing.T, payload string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Flush(); err != nil {
		t.Fatal(err)
	}
	return append([]byte(nil), buf.Bytes()...)
}

func serveTruncatedGzipRange(truncated []byte) func(w http.ResponseWriter, r *http.Request, ranged bool) {
	return func(w http.ResponseWriter, _ *http.Request, ranged bool) {
		if !ranged {
			_, _ = io.WriteString(w, sniffPlaylistBody)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(truncated)-1, len(truncated)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(truncated)
	}
}

// TestSnifferRetriesTruncatedRangedGzipPrefix covers a ranged gzip response
// that decodes a recognisable "#EXTM3U" prefix before failing: the truncated
// 206 must be retried without Range instead of being cached as a playlist.
func TestSnifferRetriesTruncatedRangedGzipPrefix(t *testing.T) {
	server := newSniffRangeServer(t, serveTruncatedGzipRange(truncatedGzipStream(t, "#EXTM3U\n")))
	sniffer := NewPlaylistSniffer(server.srv.Client())
	out := sniffer.Sniff(t.Context(), server.srv.URL, nil, "")
	if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
		t.Fatalf("outcome = %+v, want a cacheable playlist after the full-body retry", out)
	}
	ranges := server.recorded()
	if len(ranges) != 2 || ranges[0] == "" || ranges[1] != "" {
		t.Fatalf("range headers = %v, want a ranged request followed by a plain one", ranges)
	}
}

// TestSnifferExplicitRangeRejectsTruncatedRangedGzip verifies that a
// caller-supplied Range disables the retry: exactly one request is made and the
// truncated ranged gzip is rejected without being cached.
func TestSnifferExplicitRangeRejectsTruncatedRangedGzip(t *testing.T) {
	server := newSniffRangeServer(t, serveTruncatedGzipRange(truncatedGzipStream(t, "#EXTM3U\n")))
	sniffer := NewPlaylistSniffer(server.srv.Client())
	out := sniffer.Sniff(t.Context(), server.srv.URL, map[string]string{"Range": "bytes=0-65535"}, "")
	if out.Kind != SniffOutcomeRejected || out.Cacheable {
		t.Fatalf("outcome = %+v, want an uncacheable rejection", out)
	}
	ranges := server.recorded()
	if len(ranges) != 1 || ranges[0] != "bytes=0-65535" {
		t.Fatalf("range headers = %v, want exactly the caller's Range", ranges)
	}
}

func TestSnifferDoesNotCacheInconclusiveCappedRetry(t *testing.T) {
	const header = "#EXTM3U\n"
	prefix := header + "#" + strings.Repeat(" ", maxSniffPrefixBytes-len(header)-2) + "\n"
	full := prefix + "#EXT-X-TARGETDURATION:8\n#EXTINF:8,\nseg.ts\n"
	server := newSniffRangeServer(t, func(w http.ResponseWriter, _ *http.Request, ranged bool) {
		if ranged {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(prefix)-1, len(full)))
			w.WriteHeader(http.StatusPartialContent)
			io.WriteString(w, prefix)
			return
		}
		io.WriteString(w, full)
	})
	sniffer := NewPlaylistSniffer(server.srv.Client())
	for range 2 {
		if got := sniffer.Sniff(t.Context(), server.srv.URL, nil, ""); got.Kind != SniffOutcomeRejected || got.Cacheable {
			t.Errorf("capped retry = %+v, want uncacheable inconclusive outcome", got)
		}
	}
	if got := server.recorded(); !slices.Equal(got, []string{"bytes=0-65535", "", "bytes=0-65535", ""}) {
		t.Errorf("origin ranges = %q, want two independent ranged probes and full retries", got)
	}
}

func TestSnifferDoesNotClassifyNonzeroRangeAsHLS(t *testing.T) {
	const manifest = "#EXTM3U\n#EXT-X-TARGETDURATION:8\n#EXTINF:8,\nseg.ts\n"
	for _, offset := range []int{0, 100} {
		t.Run(fmt.Sprint(offset), func(t *testing.T) {
			server := newSniffRangeServer(t, func(w http.ResponseWriter, _ *http.Request, _ bool) {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/500", offset, offset+len(manifest)-1))
				w.WriteHeader(http.StatusPartialContent)
				io.WriteString(w, manifest)
			})
			sniffer := NewPlaylistSniffer(server.srv.Client())
			rangeHeader := fmt.Sprintf("bytes=%d-", offset)
			wantKind, wantCache := SniffOutcomeRejected, false
			wantRanges := []string{rangeHeader, rangeHeader}
			if offset == 0 {
				wantKind, wantCache = SniffOutcomeSingleStream, true
				wantRanges = wantRanges[:1]
			}
			for range 2 {
				if got := sniffer.Sniff(t.Context(), server.srv.URL, map[string]string{"Range": rangeHeader}, ""); got.Kind != wantKind || got.Cacheable != wantCache {
					t.Errorf("classification = %+v, want %s (cacheable %t)", got, wantKind, wantCache)
				}
			}
			if got := server.recorded(); !slices.Equal(got, wantRanges) {
				t.Errorf("origin ranges = %q, want %q", got, wantRanges)
			}
		})
	}
}

func TestSnifferRejectsMismatchedContentRangeSpan(t *testing.T) {
	const manifest = "#EXTM3U\n#EXT-X-TARGETDURATION:8\n#EXTINF:8,\nseg.ts\n"
	var gzipped bytes.Buffer
	zw := gzip.NewWriter(&gzipped)
	if _, err := io.WriteString(zw, manifest); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name         string
		contentRange string
		chunked      bool
		gzip         bool
	}{
		{"longer than declared span with content-length", "bytes 0-1/100", false, false},
		{"longer than declared span chunked", "bytes 0-1/100", true, false},
		{"shorter than declared span at EOF", fmt.Sprintf("bytes 0-%d/200", len(manifest)+20), true, false},
		{"gzip longer than declared span", "bytes 0-1/100", true, true},
		{"gzip shorter than declared span", fmt.Sprintf("bytes 0-%d/200", gzipped.Len()+20), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newSniffRangeServer(t, func(w http.ResponseWriter, _ *http.Request, ranged bool) {
				if !ranged {
					_, _ = io.WriteString(w, manifest)
					return
				}
				w.Header().Set("Content-Range", tc.contentRange)
				if tc.gzip {
					w.Header().Set("Content-Encoding", "gzip")
				}
				w.WriteHeader(http.StatusPartialContent)
				if tc.chunked {
					w.(http.Flusher).Flush()
				}
				if tc.gzip {
					_, _ = w.Write(gzipped.Bytes())
				} else {
					_, _ = io.WriteString(w, manifest)
				}
			})

			// Explicit range: must reject and NEVER cache across repeated probes.
			sniffer := NewPlaylistSniffer(server.srv.Client())
			headers := map[string]string{"Range": "bytes=0-65535"}
			for i := range 2 {
				got := sniffer.Sniff(t.Context(), server.srv.URL, headers, "")
				if got.Kind != SniffOutcomeRejected || got.Cacheable {
					t.Fatalf("explicit range probe %d = %+v, want uncacheable rejection", i+1, got)
				}
			}
			if got := server.recorded(); !slices.Equal(got, []string{"bytes=0-65535", "bytes=0-65535"}) {
				t.Fatalf("explicit range probes = %q, want 2 uncached requests", got)
			}

			// Synthetic range: must reject the contradictory 206 and retry without Range.
			sniffer.ClearCache()
			got := sniffer.Sniff(t.Context(), server.srv.URL, nil, "")
			if got.Kind != SniffOutcomeSingleStream || !got.Cacheable {
				t.Fatalf("synthetic range retry outcome = %+v, want cacheable HLS after full retry", got)
			}
			if got := server.recorded(); !slices.Equal(got, []string{"bytes=0-65535", "bytes=0-65535", "bytes=0-65535", ""}) {
				t.Fatalf("origin ranges after synthetic retry = %q", got)
			}
		})
	}
}

func TestSnifferReturnsImmediatelyOnDecisiveCappedOpenStream(t *testing.T) {
	const lead = "#EXTM3U\n#EXT-X-TARGETDURATION:8\n#EXTINF:8,\nseg.ts\n"
	pad := "#" + strings.Repeat("a", maxSniffPrefixBytes-len(lead)-2) + "\n"
	payload := lead + pad
	if len(payload) != maxSniffPrefixBytes {
		t.Fatalf("payload len = %d, want %d", len(payload), maxSniffPrefixBytes)
	}

	streamClosed := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, payload)
		w.(http.Flusher).Flush()
		// Hold the connection open after delivering exactly maxSniffPrefixBytes.
		<-r.Context().Done()
		close(streamClosed)
	}))
	t.Cleanup(srv.Close)

	client := srv.Client()
	client.Timeout = 5 * time.Second
	sniffer := NewPlaylistSniffer(client)

	start := time.Now()
	out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
	elapsed := time.Since(start)
	if out.Kind != SniffOutcomeSingleStream || !out.Cacheable {
		t.Fatalf("open stream outcome = %+v, want cacheable single_stream", out)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("Sniff blocked for %v waiting for extra probe byte on a decisive HLS prefix", elapsed)
	}
	select {
	case <-streamClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("Sniff left the open stream handler running after returning")
	}
}
