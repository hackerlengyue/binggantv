package scan

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestHTTPProbeAndRunRetryWithoutSyntheticRangeOn400And403(t *testing.T) {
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
		rejectStatus int
		gzipped      bool
	}{
		{name: "403_plain", rejectStatus: http.StatusForbidden},
		{name: "400_plain", rejectStatus: http.StatusBadRequest},
		{name: "403_gzip", rejectStatus: http.StatusForbidden, gzipped: true},
		{name: "400_gzip", rejectStatus: http.StatusBadRequest, gzipped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var rangeHeaders []string
			var authHeaders []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				rangeHeaders = append(rangeHeaders, r.Header.Get("Range"))
				authHeaders = append(authHeaders, r.Header.Get("X-Scan-Auth"))
				mu.Unlock()
				if r.Header.Get("X-Scan-Auth") != "scan-secret" {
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

			meta, err := HTTPProbe(t.Context(), srv.Client(), srv.URL+"/stream.php?id=1", "ScanUA/1.0", map[string]string{
				"X-Scan-Auth": "scan-secret",
			})
			if err != nil {
				t.Fatalf("HTTPProbe failed on Range-%d origin: %v", tc.rejectStatus, err)
			}
			if meta.StatusCode != http.StatusOK {
				t.Fatalf("StatusCode = %d, want 200", meta.StatusCode)
			}
			mu.Lock()
			gotRanges := append([]string(nil), rangeHeaders...)
			gotAuth := append([]string(nil), authHeaders...)
			rangeHeaders = nil
			authHeaders = nil
			mu.Unlock()
			if len(gotRanges) != 2 || gotRanges[0] != "bytes=0-65535" || gotRanges[1] != "" {
				t.Fatalf("HTTPProbe Range headers = %q, want [bytes=0-65535, \"\"]", gotRanges)
			}
			if len(gotAuth) != 2 || gotAuth[0] != "scan-secret" || gotAuth[1] != "scan-secret" {
				t.Fatalf("HTTPProbe auth headers = %q, want preserved on retry", gotAuth)
			}

			results, phase, err := Run(t.Context(), Config{
				Template:      srv.URL + "/stream.php?id=(1-1)",
				Mode:          ModeHTTP,
				Concurrency:   1,
				Timeout:       5 * time.Second,
				MaxCandidates: 10,
				UserAgent:     "ScanUA/1.0",
				Headers:       map[string]string{"X-Scan-Auth": "scan-secret"},
				Client:        srv.Client(),
			}, nil)
			if err != nil || phase != PhaseCompleted {
				t.Fatalf("Run failed: phase=%v err=%v", phase, err)
			}
			if len(results) != 1 || !results[0].Reachable || results[0].Meta.StatusCode != http.StatusOK {
				t.Fatalf("Run results = %+v, want 1 reachable result with HTTP 200", results)
			}
		})
	}
}

func TestHTTPProbePreservesExplicitRangeOn403And400(t *testing.T) {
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

			meta, err := HTTPProbe(t.Context(), srv.Client(), srv.URL+"/stream.php", "ScanUA/1.0", map[string]string{
				"Range": "bytes=0-2047",
			})
			if err == nil || meta.StatusCode != rejectStatus {
				t.Fatalf("HTTPProbe with explicit Range = (meta=%+v, err=%v), want HTTP %d error", meta, err, rejectStatus)
			}
			mu.Lock()
			gotRanges := append([]string(nil), rangeHeaders...)
			mu.Unlock()
			if len(gotRanges) != 1 || gotRanges[0] != "bytes=0-2047" {
				t.Fatalf("explicit Range requests = %q, want single request with bytes=0-2047", gotRanges)
			}
		})
	}
}
