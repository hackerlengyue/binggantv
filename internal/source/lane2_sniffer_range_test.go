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
