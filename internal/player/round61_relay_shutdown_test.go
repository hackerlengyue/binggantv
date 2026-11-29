package player

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestRound61RelayConcurrentCloseWaitsForStoppingSessions proves two Close
// calls racing on one server both wait for the sessions it claimed. The first
// Close must move the routable session into the pending set while it still
// holds the server lock; otherwise the second Close can observe an empty
// registry and report the server closed while the teardown is still running.
func TestRound61RelayConcurrentCloseWaitsForStoppingSessions(t *testing.T) {
	srv := NewRelayServer(false)
	_, epoch, srvCtx, err := srv.ensureStarted()
	if err != nil {
		t.Fatalf("ensureStarted: %v", err)
	}
	release := make(chan struct{})
	sess := &Session{ID: "round61-concurrent-close", cmdDone: release}
	if err := srv.registerSession(srvCtx, epoch, sess); err != nil {
		t.Fatalf("registerSession: %v", err)
	}

	// Queue both Close calls on the server lock so the winner's critical
	// section is immediately followed by the loser's. This is the window where
	// clearing sessions before registering them in pendingStops let a second
	// Close return early.
	srv.mu.Lock()
	closed := []chan error{make(chan error, 1), make(chan error, 1)}
	for _, ch := range closed {
		go func(ch chan error) { ch <- srv.Close() }(ch)
	}
	time.Sleep(50 * time.Millisecond)
	srv.mu.Unlock()

	// Both Closes are now past the registry snapshot; the session teardown is
	// blocked on release, so neither may return.
	waitForSessionStopClaim(t, sess)
	for i, ch := range closed {
		select {
		case closeErr := <-ch:
			t.Fatalf("Close #%d returned (%v) before the stopping session cleanup finished", i+1, closeErr)
		case <-time.After(100 * time.Millisecond):
		}
	}

	close(release)
	for i, ch := range closed {
		select {
		case closeErr := <-ch:
			if closeErr != nil {
				t.Fatalf("Close #%d after the teardown finished: %v", i+1, closeErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("Close #%d did not return after the session teardown finished", i+1)
		}
	}
}

// TestRound61RelayCloseWaitsForInFlightFFmpegStart proves Close aborts an
// in-flight FFmpeg StartSession and does not return until that attempt has
// reaped its process and removed its temp directory. The temp-dir seam holds
// the cleanup open, so an early Close return is deterministic rather than a
// scheduling race.
func TestRound61RelayCloseWaitsForInFlightFFmpegStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("FFmpeg process fixture requires a shell")
	}
	markerDir := t.TempDir()
	startMarker := filepath.Join(markerDir, "started")
	ffmpeg := round57FFmpegScript(t, fmt.Sprintf(`
printf '%%s\n%%s\n' "$dir" "$$" > %q.tmp
mv %q.tmp %q
while :; do sleep 0.02; done
`, startMarker, startMarker, startMarker))

	cleanupEntered := make(chan string, 1)
	allowCleanup := make(chan struct{})
	originalRemove := relayRemoveTempDir
	relayRemoveTempDir = func(dir string) {
		if dir == "" {
			originalRemove(dir)
			return
		}
		select {
		case cleanupEntered <- dir:
		default:
		}
		<-allowCleanup
		originalRemove(dir)
	}
	t.Cleanup(func() { relayRemoveTempDir = originalRemove })

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte{0x47, 0x00, 0x00, 0x00})
		}
	}))
	defer origin.Close()

	srv := NewRelayServer(false)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	startResult := make(chan error, 1)
	go func() {
		sess, err := srv.StartSession(ctx, StreamOptions{
			URL:                origin.URL + "/demo-a",
			FFmpegPath:         ffmpeg,
			HTTPClient:         origin.Client(),
			DisableSystemProxy: true,
			Timeout:            time.Second,
		})
		if sess != nil {
			sess.Stop()
		}
		startResult <- err
	}()

	started := waitForMarkerContent(t, startMarker, 5*time.Second)
	lines := strings.SplitN(strings.TrimSpace(started), "\n", 2)
	if len(lines) != 2 {
		t.Fatalf("FFmpeg fixture marker %q, want temp dir and pid lines", started)
	}
	dir, pidText := lines[0], lines[1]
	pid, err := strconv.Atoi(strings.TrimSpace(pidText))
	if err != nil {
		t.Fatalf("FFmpeg fixture pid %q: %v", pidText, err)
	}

	closed := make(chan error, 1)
	go func() { closed <- srv.Close() }()

	select {
	case got := <-cleanupEntered:
		if got != dir {
			t.Fatalf("cleanup temp dir = %q, want %q", got, dir)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not abort the in-flight FFmpeg StartSession")
	}

	// The process must already be reaped before the temp directory is removed.
	if proc, findErr := os.FindProcess(pid); findErr == nil {
		if sigErr := proc.Signal(syscall.Signal(0)); sigErr == nil {
			t.Fatalf("FFmpeg process %d still running while startup cleanup was in progress", pid)
		}
	}

	select {
	case closeErr := <-closed:
		t.Fatalf("Close returned (%v) before the in-flight startup cleanup finished", closeErr)
	case <-time.After(200 * time.Millisecond):
	}

	close(allowCleanup)
	select {
	case closeErr := <-closed:
		if closeErr != nil {
			t.Fatalf("Close after the startup cleanup finished: %v", closeErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after the in-flight startup cleanup finished")
	}

	select {
	case startErr := <-startResult:
		if startErr == nil {
			t.Fatal("StartSession succeeded after RelayServer.Close")
		}
		if mode := FailedRelayMode(startErr); mode != "ffmpeg-hls" {
			t.Fatalf("FailedRelayMode(%v) = %q, want ffmpeg-hls", startErr, mode)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("StartSession did not return after Close")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("aborted FFmpeg startup left its temp dir behind: %v", err)
	}
}

// waitForMarkerContent polls a fixture marker file until it has content.
func waitForMarkerContent(t *testing.T, path string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if raw, err := os.ReadFile(path); err == nil && len(raw) > 0 {
			return string(raw)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for marker %s", path)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestRound61RelayStartErrorCarriesFailedMode proves a startup failure carries
// the relay mode that was actually attempted: FFmpeg after probe escalation and
// the HTTP/HLS proxy path, with the original error text and unwrap chain intact.
func TestRound61RelayStartErrorCarriesFailedMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("FFmpeg process fixture requires a shell")
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte{0x47, 0x00, 0x00, 0x00})
		}
	}))
	defer origin.Close()

	// ForceTransmux is false, but the raw-TS probe escalates to FFmpeg; the
	// fake binary exits before producing a playlist.
	ffmpeg := round57FFmpegScript(t, "exit 1\n")
	relay := NewRelayServer(false)
	t.Cleanup(func() { _ = relay.Close() })

	_, err := relay.StartSession(t.Context(), StreamOptions{
		URL:                origin.URL + "/demo-a",
		FFmpegPath:         ffmpeg,
		HTTPClient:         origin.Client(),
		DisableSystemProxy: true,
		Timeout:            time.Second,
	})
	if err == nil {
		t.Fatal("probe-escalated FFmpeg startup unexpectedly succeeded")
	}
	if mode := FailedRelayMode(err); mode != "ffmpeg-hls" {
		t.Fatalf("FailedRelayMode(%v) = %q, want ffmpeg-hls", err, mode)
	}
	var startErr *RelayStartError
	if !errors.As(err, &startErr) || startErr.Mode != "ffmpeg-hls" || startErr.Err == nil {
		t.Fatalf("errors.As RelayStartError = %+v", startErr)
	}
	if !strings.Contains(err.Error(), "ffmpeg 转封装退出") {
		t.Fatalf("wrapped error text = %q, want the original FFmpeg failure", err.Error())
	}

	// A plain HLS URL stays on the HTTP proxy path; the invalid proxy fails it.
	_, err = relay.StartSession(t.Context(), StreamOptions{
		URL:      origin.URL + "/live.m3u8",
		ProxyURL: "ftp://127.0.0.1:21",
	})
	if err == nil {
		t.Fatal("HTTP proxy startup with an unsupported proxy protocol unexpectedly succeeded")
	}
	if mode := FailedRelayMode(err); mode != "hls-proxy" {
		t.Fatalf("FailedRelayMode(%v) = %q, want hls-proxy", err, mode)
	}

	_, err = relay.StartHTTPProxySession(t.Context(), StreamOptions{
		URL:      origin.URL + "/live.m3u8",
		ProxyURL: "ftp://127.0.0.1:21",
	})
	if err == nil {
		t.Fatal("StartHTTPProxySession with an unsupported proxy protocol unexpectedly succeeded")
	}
	if mode := FailedRelayMode(err); mode != "hls-proxy" {
		t.Fatalf("FailedRelayMode(%v) = %q, want hls-proxy", err, mode)
	}

	if mode := FailedRelayMode(errors.New("other")); mode != "" {
		t.Fatalf("FailedRelayMode(plain error) = %q, want empty", mode)
	}
}
