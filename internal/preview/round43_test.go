package preview

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"kankan/internal/scan"
)

func TestRound43LiveMPEGTSPublishesLatencyWithoutEOF(t *testing.T) {
	const limit = 500 * time.Millisecond
	// Two MPEG-TS null packets with a payload and consecutive continuity counters.
	packets := bytes.Repeat([]byte{0xff}, 2*188)
	copy(packets, []byte{0x47, 0x1f, 0xff, 0x10})
	copy(packets[188:], []byte{0x47, 0x1f, 0xff, 0x11})
	release := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(packets)
		w.(http.Flusher).Flush()
		<-release
	}))
	t.Cleanup(origin.Close)
	t.Cleanup(func() { close(release) })
	url := origin.URL + "/demo-a.php"

	t.Run("direct latency probe", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		start := time.Now()
		got := ProbeStreamLatency(ctx, origin.Client(), url, "", nil)
		if elapsed := time.Since(start); !got.Reachable || elapsed >= limit {
			t.Fatalf("latency probe returned %+v after %s; want reachable within %s", got, elapsed, limit)
		}
	})
	t.Run("latency badge callback", func(t *testing.T) {
		manager := NewManager(t.TempDir(), "", 1, time.Second)
		t.Cleanup(manager.CancelAll)
		callback := make(chan LatencyEntry, 1)
		manager.RequestLatency(t.Context(), origin.Client(), "demo-a", url, "", nil, func(entry LatencyEntry) {
			callback <- entry
		})
		select {
		case got := <-callback:
			if !got.Reachable {
				t.Fatalf("latency badge returned %+v; want reachable", got)
			}
		case <-time.After(limit):
			t.Fatalf("latency badge callback did not run within %s", limit)
		}
	})
	t.Run("HTTP scanner", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		meta, err := scan.HTTPProbe(ctx, origin.Client(), url, "", nil)
		if err != nil || meta.Latency >= limit {
			t.Fatalf("HTTP scanner returned %+v, %v; want reachable within %s", meta, err, limit)
		}
	})
}

func TestRound43LatencyRejectsTrickledHTMLAfterComment(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry=%t", retry), func(t *testing.T) {
			ranges := make(chan string, 2)
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rangeHeader := r.Header.Get("Range")
				ranges <- rangeHeader
				if retry && rangeHeader != "" {
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				for _, chunk := range []string{"<!--demo-a-->", "<!DOC", "TYPE html><html>demo-b</html>"} {
					_, _ = fmt.Fprint(w, chunk)
					w.(http.Flusher).Flush()
					select {
					case <-r.Context().Done():
						return
					case <-time.After(10 * time.Millisecond):
					}
				}
				<-r.Context().Done()
			}))
			defer origin.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			start := time.Now()
			got := ProbeStreamLatency(ctx, origin.Client(), origin.URL+"/demo-a.php", "", nil)
			if elapsed := time.Since(start); got.Reachable || elapsed >= 500*time.Millisecond {
				t.Fatalf("HTML probe returned %+v after %s; want unreachable within 500 ms", got, elapsed)
			}
			var observed []string
			for len(ranges) > 0 {
				observed = append(observed, <-ranges)
			}
			want := []string{"bytes=0-1023"}
			if retry {
				want = append(want, "")
			}
			if !slices.Equal(observed, want) {
				t.Fatalf("Range headers = %q, want %q", observed, want)
			}
		})
	}
}
