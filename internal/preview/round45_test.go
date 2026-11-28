package preview

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"kankan/internal/scan"
)

func TestRound45LatencyRejectsEmptyOKAndAcceptsOpenMedia(t *testing.T) {
	packets := bytes.Repeat([]byte{0xff}, 2*188)
	copy(packets, []byte{0x47, 0x1f, 0xff, 0x10})
	copy(packets[188:], []byte{0x47, 0x1f, 0xff, 0x11})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		if r.URL.Path == "/demo-a.ts" {
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = w.Write(packets)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(origin.Close)

	const deadline = time.Second
	for _, tc := range []struct {
		path      string
		reachable bool
	}{
		{"/demo-a.ts", false},
		{"/demo-b.ts", true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			url := origin.URL + tc.path
			ctx, cancel := context.WithTimeout(t.Context(), deadline)
			defer cancel()
			got := ProbeStreamLatency(ctx, origin.Client(), url, "", nil)
			if got.Reachable != tc.reachable || got.DelayMs <= 0 {
				t.Fatalf("direct probe = %+v, want reachable=%t with HTTP response timing", got, tc.reachable)
			}

			manager := NewManager(t.TempDir(), "", 1, deadline)
			t.Cleanup(manager.CancelAll)
			callback := make(chan LatencyEntry, 1)
			manager.RequestLatency(t.Context(), origin.Client(), tc.path, url, "", nil, func(entry LatencyEntry) {
				callback <- entry
			})
			select {
			case got := <-callback:
				if got.Reachable != tc.reachable || got.DelayMs <= 0 {
					t.Fatalf("latency badge = %+v, want reachable=%t with HTTP response timing", got, tc.reachable)
				}
				if cached, ok := manager.GetLatency(tc.path); !ok || cached != got {
					t.Fatalf("cached latency = %+v, present=%t, want %+v", cached, ok, got)
				}
			case <-time.After(deadline):
				t.Fatalf("latency badge did not respond within %s", deadline)
			}

			ctx, cancelScan := context.WithTimeout(t.Context(), deadline)
			defer cancelScan()
			meta, err := scan.HTTPProbe(ctx, origin.Client(), url, "", nil)
			if (err == nil) != tc.reachable || meta.StatusCode != http.StatusOK {
				t.Fatalf("HTTP scanner = %+v, %v, want reachable=%t from HTTP 200", meta, err, tc.reachable)
			}
		})
	}
}
