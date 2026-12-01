package preview

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestWave11ThumbnailGuardedHTTPInput(t *testing.T) {
	for _, tc := range []struct {
		name, streamURL string
		wantProxy       bool
	}{
		{"public", "https://origin.example/live.m3u8", true},
		{"userinfo", "http://viewer:fixture-secret@127.0.0.1/live.m3u8", true},
		{"loopback", "http://127.0.0.1/live.m3u8", false},
		{"LAN", "http://192.168.1.2/live.m3u8", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := captureGrabArgv(t, ThumbnailRequest{StreamURL: tc.streamURL, DisableSystemProxy: true})
			if err != nil {
				t.Fatal(err)
			}
			target, ok := previewArgValue(args, "-i")
			if !ok {
				t.Fatal("FFmpeg received no input")
			}
			if tc.wantProxy {
				proxy, err := url.Parse(target)
				if err != nil || target == tc.streamURL || proxy.Hostname() != "127.0.0.1" || proxy.User != nil {
					t.Fatalf("FFmpeg did not receive a credential-free loopback proxy URL: %q", target)
				}
			} else if target != tc.streamURL {
				t.Fatalf("local input changed from %q to %q", tc.streamURL, target)
			}
		})
	}
}

func TestWave11ThumbnailRejectsNetworkFilePaths(t *testing.T) {
	for _, path := range []string{
		`\\fixture.invalid\share\movie.mp4`, "//fixture.invalid/share/movie.mp4",
		`\\?\UNC\fixture.invalid\share\movie.mp4`, `\\?\C:\media\movie.mp4`, `\\.\pipe\media`,
		"//?/C:/media/movie.mp4", "//./pipe/media", `/\fixture.invalid\share\movie.mp4`,
	} {
		if got, err := previewNormalizedMediaInput(path); err == nil {
			t.Errorf("accepted %q as %q", path, got)
		}
	}
	for _, path := range []string{"/tmp/movie.mp4", "clips/movie.mp4", `C:\media\movie.mp4`} {
		if got, err := previewNormalizedMediaInput(path); err != nil || got != path {
			t.Errorf("local path %q normalized to %q (%v)", path, got, err)
		}
	}
}

func TestWave11ForcedLatencyBoundsGoroutines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewManager("", "", 1, time.Second)
		defer m.CancelAll()
		cancelledCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		gate := make(chan struct{})
		var started atomic.Int32
		client := &http.Client{Transport: latencyTransportFunc(func(req *http.Request) (*http.Response, error) {
			started.Add(1)
			select {
			case <-req.Context().Done():
				return nil, req.Context().Err()
			case <-gate:
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("media"))}, nil
			}
		})}
		baseline := runtime.NumGoroutine()
		const count = 500
		results := make(chan string, count)
		for i := range count {
			key := fmt.Sprint(i)
			ctx := t.Context()
			if i%2 == 1 {
				ctx = cancelledCtx
			}
			m.RefreshLatency(ctx, client, key, "http://127.0.0.1/"+key, "", nil, func(entry LatencyEntry) {
				if !entry.Reachable {
					t.Errorf("probe %s failed: %+v", key, entry)
				}
				results <- key
			})
		}
		synctest.Wait()
		if active := runtime.NumGoroutine() - baseline; active > maxLatencyConcurrency+8 {
			t.Errorf("500 submissions created %d goroutines", active)
		}
		if got := started.Load(); got != maxLatencyConcurrency {
			t.Errorf("probes started while blocked = %d, want %d", got, maxLatencyConcurrency)
		}
		cancel()
		synctest.Wait()
		if _, pending := m.IsPendingOrCooling("499"); pending {
			t.Error("cancelled queued job is still marked pending")
		}
		close(gate)
		synctest.Wait()
		if got := len(results); got != count/2 {
			t.Errorf("completed %d probes, want %d", got, count/2)
		}
		for i := range count {
			entry, cached := m.GetLatency(fmt.Sprint(i))
			if want := i%2 == 0; cached != want || (cached && !entry.Reachable) {
				t.Errorf("probe %d cache = %+v, %t (want cached=%t)", i, entry, cached, want)
			}
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if len(m.latInFlight) != 0 || len(m.latPending) != 0 || m.latDispatching {
			t.Fatal("latency work survived queue drain")
		}
	})
}
