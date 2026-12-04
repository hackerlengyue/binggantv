package source

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestPlaylistSnifferRetriesWithoutSyntheticRangeOn400And403(t *testing.T) {
	const hlsManifest = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg0.ts\n"

	gzipBody := func(t *testing.T, raw string) []byte {
		t.Helper()
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		if _, err := io.WriteString(zw, raw); err != nil {
			t.Fatalf("gzip write: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("gzip close: %v", err)
		}
		return buf.Bytes()
	}

	for _, tc := range []struct {
		name         string
		path         string
		rejectStatus int
		gzipped      bool
	}{
		{name: "stream_php_403_plain", path: "/stream.php?id=1", rejectStatus: http.StatusForbidden},
		{name: "stream_php_400_plain", path: "/stream.php?id=2", rejectStatus: http.StatusBadRequest},
		{name: "extensionless_live_403_gzip", path: "/live", rejectStatus: http.StatusForbidden, gzipped: true},
		{name: "extensionless_live_400_gzip", path: "/live?hd=1", rejectStatus: http.StatusBadRequest, gzipped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var rangeHeaders []string
			var authHeaders []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				rangeHeaders = append(rangeHeaders, r.Header.Get("Range"))
				authHeaders = append(authHeaders, r.Header.Get("X-Stream-Token"))
				mu.Unlock()
				if r.Header.Get("X-Stream-Token") != "tok-123" {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				if r.Header.Get("Range") != "" {
					http.Error(w, "range rejected", tc.rejectStatus)
					return
				}
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				if tc.gzipped {
					w.Header().Set("Content-Encoding", "gzip")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(gzipBody(t, hlsManifest))
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, hlsManifest)
			}))
			defer srv.Close()

			sniffer := NewPlaylistSniffer(srv.Client())
			out := sniffer.Sniff(t.Context(), srv.URL+tc.path, map[string]string{
				"X-Stream-Token": "tok-123",
			}, "TestUA/1.0")
			if out.Kind != SniffOutcomeSingleStream {
				t.Fatalf("Sniff() = %+v, want SniffOutcomeSingleStream", out)
			}
			mu.Lock()
			gotRanges := append([]string(nil), rangeHeaders...)
			gotAuth := append([]string(nil), authHeaders...)
			mu.Unlock()
			if len(gotRanges) != 2 || gotRanges[0] == "" || gotRanges[1] != "" {
				t.Fatalf("observed Range headers = %q, want [synthetic, \"\"]", gotRanges)
			}
			if len(gotAuth) != 2 || gotAuth[0] != "tok-123" || gotAuth[1] != "tok-123" {
				t.Fatalf("observed auth headers = %q, want preserved on retry", gotAuth)
			}
		})
	}
}

func TestPlaylistSnifferPreservesExplicitRangeOn403And400(t *testing.T) {
	for _, rejectStatus := range []int{http.StatusForbidden, http.StatusBadRequest} {
		t.Run(http.StatusText(rejectStatus), func(t *testing.T) {
			var mu sync.Mutex
			var rangeHeaders []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				rangeHeaders = append(rangeHeaders, r.Header.Get("Range"))
				mu.Unlock()
				if r.Header.Get("Range") != "" {
					http.Error(w, "range rejected", rejectStatus)
					return
				}
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg0.ts\n")
			}))
			defer srv.Close()

			sniffer := NewPlaylistSniffer(srv.Client())
			out := sniffer.Sniff(t.Context(), srv.URL+"/stream.php", map[string]string{
				"Range": "bytes=0-1023",
			}, "TestUA/1.0")
			if out.Kind != SniffOutcomeRejected || out.StatusCode != rejectStatus {
				t.Fatalf("Sniff() with explicit Range = %+v, want rejected with status %d", out, rejectStatus)
			}
			mu.Lock()
			gotRanges := append([]string(nil), rangeHeaders...)
			mu.Unlock()
			if len(gotRanges) != 1 || gotRanges[0] != "bytes=0-1023" {
				t.Fatalf("explicit Range requests = %q, want single request with bytes=0-1023", gotRanges)
			}
		})
	}
}

func TestPlaylistSnifferRetriesSyntheticRangeAtMostOnceWhenAlways403(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer srv.Close()

	sniffer := NewPlaylistSniffer(srv.Client())
	out := sniffer.Sniff(t.Context(), srv.URL+"/stream.php", nil, "TestUA/1.0")
	if out.Kind != SniffOutcomeRejected || out.StatusCode != http.StatusForbidden {
		t.Fatalf("Sniff() = %+v, want rejected 403", out)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2 (synthetic range + single unranged retry)", calls)
	}
}
