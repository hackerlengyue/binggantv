package scan

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func TestRound41HTTPScanRetriesWithoutRange(t *testing.T) {
	const manifest = "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1.0,\ndemo-b.ts\n#EXT-X-ENDLIST\n"
	for _, tc := range []struct {
		path, contentType, body string
		finalStatus             int
		rejectRange, reachable  bool
	}{
		{"/demo-a.m3u8", "text/plain", manifest, 200, true, true},
		{"/demo-a", "text/plain", manifest, 200, true, true},
		{"/demo-a.php", "text/plain", manifest, 200, true, true},
		{"/demo-b", "text/plain", manifest, 404, false, false},
		{"/demo-c", "text/plain", manifest, 500, true, false},
		{"/demo-d", "text/html", "<html>demo-a</html>", 200, true, false},
		{"/demo-e", "application/octet-stream", "<html>demo-a</html>", 200, false, false},
		{"/demo-f", "text/plain", manifest, 416, true, false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			observed := make(chan string, 8)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.path || r.Method != http.MethodGet ||
					r.Host != "demo-a.test" || r.UserAgent() != "demo-a" || r.Header.Get("X-Demo") != "sample-header" {
					t.Errorf("unexpected request: %s %s host=%s %v", r.Method, r.URL, r.Host, r.Header)
				}
				rng := r.Header.Get("Range")
				observed <- rng
				if tc.rejectRange && rng != "" {
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.finalStatus)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()

			headers := map[string]string{"X-Demo": "sample-header", "Host": "demo-a.test"}
			meta, err := HTTPProbe(t.Context(), srv.Client(), srv.URL+tc.path, "demo-a", headers)
			if (err == nil) != tc.reachable || meta.StatusCode != tc.finalStatus || meta.ContentType != tc.contentType || meta.Latency <= 0 {
				t.Errorf("HTTPProbe = %+v, %v, want reachable=%t with status %d", meta, err, tc.reachable, tc.finalStatus)
			}

			results, phase, err := Run(t.Context(), Config{
				Template: srv.URL + tc.path + "?n=(1-1)", Mode: ModeHTTP,
				Concurrency: 1, Timeout: 2 * time.Second, MaxCandidates: 1,
				Client: srv.Client(), UserAgent: "demo-a", Headers: headers,
			}, nil)
			if err != nil || phase != PhaseCompleted || len(results) != 1 {
				t.Fatalf("Run = %+v, %v, %v", results, phase, err)
			}
			if got := results[0]; got.Reachable != tc.reachable || (got.Error == "") != tc.reachable ||
				got.Meta.StatusCode != tc.finalStatus {
				t.Errorf("scan result = %+v, want reachable=%t with status %d", got, tc.reachable, tc.finalStatus)
			}
			var ranges []string
			for len(observed) > 0 {
				ranges = append(ranges, <-observed)
			}
			want := []string{"bytes=0-65535", "bytes=0-65535"}
			if tc.rejectRange {
				want = []string{"bytes=0-65535", "", "bytes=0-65535", ""}
			}
			if !slices.Equal(ranges, want) {
				t.Errorf("Range requests = %q, want %q", ranges, want)
			}
		})
	}
}

func TestRound41HTTPProbePreservesCallerRange(t *testing.T) {
	const callerRange = "bytes=100-200"
	requests := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Header.Get("Range")
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
	}))
	defer srv.Close()
	meta, err := HTTPProbe(t.Context(), srv.Client(), srv.URL+"/demo-a.php", "", map[string]string{"range": callerRange})
	if err == nil || err.Error() != "HTTP media probe returned status 416" || meta.StatusCode != 416 {
		t.Errorf("probe = %+v, %v, want status 416", meta, err)
	}
	if len(requests) != 1 || <-requests != callerRange {
		t.Fatal("probe retried or changed the supplied Range")
	}
}

func TestRound41HTTPProbeClosesBothBodiesOnRetry(t *testing.T) {
	firstClosed, retryClosed := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			defer close(firstClosed)
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		} else {
			defer close(retryClosed)
			fmt.Fprint(w, "#EXTM3U\n")
		}
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("probe left the response body open")
		}
	}))
	defer srv.Close()
	if _, err := HTTPProbe(t.Context(), srv.Client(), srv.URL+"/demo-a.php", "", nil); err != nil {
		t.Fatal(err)
	}
	for _, closed := range []<-chan struct{}{firstClosed, retryClosed} {
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("HTTP response was not closed")
		}
	}
}
