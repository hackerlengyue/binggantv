package preview

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"kankan/internal/scan"
)

func TestRound44LatencyRejectsBodyTimeout(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer origin.Close()
	client := *origin.Client()
	client.Timeout = 200 * time.Millisecond
	url := origin.URL + "/demo-a.php"

	assertUnreachableAfterHeaders := func(entry LatencyEntry) {
		t.Helper()
		if entry.Reachable || entry.DelayMs <= 0 {
			t.Fatalf("result after 200 headers and body timeout = %+v", entry)
		}
	}
	assertUnreachableAfterHeaders(ProbeStreamLatency(t.Context(), &client, url, "", nil))

	manager := NewManager(t.TempDir(), "", 1, time.Second)
	t.Cleanup(manager.CancelAll)
	callback := make(chan LatencyEntry, 1)
	manager.RequestLatency(t.Context(), &client, "demo-a", url, "", nil, func(entry LatencyEntry) {
		callback <- entry
	})
	select {
	case entry := <-callback:
		assertUnreachableAfterHeaders(entry)
		if cached, ok := manager.GetLatency("demo-a"); !ok || cached != entry {
			t.Fatalf("cached result = %+v, present=%t, want %+v", cached, ok, entry)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("latency badge callback did not report the body timeout")
	}
}

func TestRound44LatencyRejectsMislabeledHTMLFragment(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("range retry=%t", retry), func(t *testing.T) {
			ranges := make(chan string, 4)
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rangeHeader := r.Header.Get("Range")
				ranges <- rangeHeader
				if retry && rangeHeader != "" {
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = fmt.Fprint(w, "<!--demo-a-->")
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-time.After(10 * time.Millisecond):
				}
				_, _ = fmt.Fprint(w, `<meta charset="utf-8"><h1>demo-b</h1>`)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer origin.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			url := origin.URL + "/demo-a.php"
			start := time.Now()
			got := ProbeStreamLatency(ctx, origin.Client(), url, "", nil)
			if elapsed := time.Since(start); got.Reachable || got.DelayMs <= 0 || elapsed >= 500*time.Millisecond {
				t.Fatalf("HTML fragment returned %+v after %s, want quick rejection after headers", got, elapsed)
			}
			if _, err := scan.HTTPProbe(ctx, origin.Client(), url, "", nil); err == nil || !strings.Contains(err.Error(), "playable media") {
				t.Fatalf("HTTP scanner returned %v for HTML fragment", err)
			}

			var requests []string
			for len(ranges) > 0 {
				requests = append(requests, <-ranges)
			}
			want := []string{"bytes=0-1023", "bytes=0-65535"}
			if retry {
				want = []string{"bytes=0-1023", "", "bytes=0-65535", ""}
			}
			if !slices.Equal(requests, want) {
				t.Fatalf("Range requests = %q, want %q", requests, want)
			}
		})
	}
}

func TestRound44LatencyAcceptsLiveMediaBeforeEOF(t *testing.T) {
	packets := bytes.Repeat([]byte{0xff}, 2*188)
	copy(packets, []byte{0x47, 0x1f, 0xff, 0x10})
	copy(packets[188:], []byte{0x47, 0x1f, 0xff, 0x11})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(packets)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer origin.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if entry := ProbeStreamLatency(ctx, origin.Client(), origin.URL+"/demo-a.php", "", nil); !entry.Reachable {
		t.Fatalf("open MPEG-TS stream was not reachable within 500 ms: %+v", entry)
	}
}
