package player

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// round62FFmpegMarker installs a fake FFmpeg that records its invocation next
// to itself and exits immediately, so a test can tell whether the FFmpeg
// engine ran at all without depending on a real binary.
func round62FFmpegMarker(t *testing.T) (ffmpegPath, invokedPath string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("FFmpeg process fixture requires a shell")
	}
	dir := t.TempDir()
	ffmpegPath = filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\nprintf invoked > \"${0%/*}/invoked\"\nexit 1\n"
	if err := os.WriteFile(ffmpegPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return ffmpegPath, filepath.Join(dir, "invoked")
}

// TestRound62SystemOnlyRetryDoesNotEscalateToFFmpeg proves a DisableProbeEscalation
// retry keeps an extensionless HTTP stream whose probe reports needsFFmpeg on
// the system HTTP proxy: the probe-driven FFmpeg escalation is skipped, while
// the same stream without the flag still escalates (the control subtest).
func TestRound62SystemOnlyRetryDoesNotEscalateToFFmpeg(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Raw MPEG-TS bytes on an extensionless URL: the probe classifies this
		// as needsFFmpeg and normally escalates to FFmpeg transmux.
		w.Header().Set("Content-Type", "video/mp2t")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte{0x47, 0x00, 0x00, 0x00, 0x47, 0x00, 0x00, 0x00})
		}
	}))
	defer origin.Close()

	ffmpeg, invoked := round62FFmpegMarker(t)

	t.Run("control escalates", func(t *testing.T) {
		srv := NewRelayServer(false)
		t.Cleanup(func() { _ = srv.Close() })
		_, err := srv.StartSession(t.Context(), StreamOptions{
			URL:                origin.URL + "/demo-a",
			FFmpegPath:         ffmpeg,
			HTTPClient:         origin.Client(),
			DisableSystemProxy: true,
			Timeout:            time.Second,
		})
		if err == nil {
			t.Fatal("probe escalation unexpectedly succeeded with a failing FFmpeg")
		}
		if mode := FailedRelayMode(err); mode != "ffmpeg-hls" {
			t.Fatalf("FailedRelayMode(%v) = %q, want ffmpeg-hls", err, mode)
		}
		if _, statErr := os.Stat(invoked); statErr != nil {
			t.Fatalf("control run did not invoke FFmpeg: %v", statErr)
		}
		if err := os.Remove(invoked); err != nil {
			t.Fatalf("reset FFmpeg marker: %v", err)
		}
	})

	t.Run("system only stays on the proxy", func(t *testing.T) {
		srv := NewRelayServer(false)
		t.Cleanup(func() { _ = srv.Close() })
		sess, err := srv.StartSession(t.Context(), StreamOptions{
			URL:                    origin.URL + "/demo-a",
			FFmpegPath:             ffmpeg,
			HTTPClient:             origin.Client(),
			DisableSystemProxy:     true,
			Timeout:                time.Second,
			DisableProbeEscalation: true,
		})
		if err != nil {
			t.Fatalf("system-only StartSession: %v", err)
		}
		defer sess.Stop()
		if sess.RelayMode != "hls-proxy" {
			t.Fatalf("RelayMode = %q, want hls-proxy", sess.RelayMode)
		}
		if _, statErr := os.Stat(invoked); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("system-only retry invoked FFmpeg (stat error %v)", statErr)
		}
	})
}

// TestRound62SystemOnlyRetryFailsNonHTTPInputsWithoutFFmpeg proves a
// DisableProbeEscalation retry reports the system path's mode for inputs the
// HTTP proxy cannot carry instead of silently starting FFmpeg again.
func TestRound62SystemOnlyRetryFailsNonHTTPInputsWithoutFFmpeg(t *testing.T) {
	ffmpeg, invoked := round62FFmpegMarker(t)
	for _, tc := range []struct {
		name string
		opts StreamOptions
	}{
		{
			name: "rtsp input",
			opts: StreamOptions{URL: "rtsp://192.0.2.10/live", FFmpegPath: ffmpeg},
		},
		{
			name: "http input with ffmpeg-only audio delay",
			opts: StreamOptions{
				URL: "http://192.0.2.10/live.m3u8", FFmpegPath: ffmpeg, AudioDelayMs: 250,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewRelayServer(false)
			t.Cleanup(func() { _ = srv.Close() })
			tc.opts.DisableProbeEscalation = true
			tc.opts.Timeout = time.Second
			_, err := srv.StartSession(t.Context(), tc.opts)
			if err == nil {
				t.Fatal("system-only StartSession unexpectedly succeeded")
			}
			if mode := FailedRelayMode(err); mode != "hls-proxy" {
				t.Fatalf("FailedRelayMode(%v) = %q, want hls-proxy", err, mode)
			}
			if _, statErr := os.Stat(invoked); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("system-only retry invoked FFmpeg (stat error %v)", statErr)
			}
		})
	}
}

// round62BlockingTransport holds every relay upstream request open until the
// test releases it, ignoring request cancellation, so srv.Shutdown stays inside
// its grace period while the test observes concurrent Close calls.
type round62BlockingTransport struct {
	entered chan<- struct{}
	release <-chan struct{}
}

func (rt round62BlockingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	select {
	case rt.entered <- struct{}{}:
	default:
	}
	<-rt.release
	return nil, errors.New("round62: released")
}

// TestRound62ConcurrentCloseWaitsForHTTPShutdown proves a second Close never
// returns while the first Close is still shutting the HTTP server down. The
// session counters are already drained at that point, so waiting only on them
// (the old behaviour) let the second caller report the server closed before
// in-flight handlers were gone.
func TestRound62ConcurrentCloseWaitsForHTTPShutdown(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer origin.Close()

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	client := &http.Client{Transport: round62BlockingTransport{entered: entered, release: release}}

	srv := NewRelayServer(false)
	sess, err := srv.StartHTTPProxySession(t.Context(), StreamOptions{
		URL:                origin.URL + "/live.m3u8",
		HTTPClient:         client,
		DisableSystemProxy: true,
		Timeout:            time.Second,
	})
	if err != nil {
		t.Fatalf("StartHTTPProxySession: %v", err)
	}
	// Drive one request through the relay and stop in the upstream round trip,
	// so the HTTP server has an active handler when Close runs.
	go func() {
		resp, getErr := http.Get(sess.LocalURL)
		if getErr == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("relay handler never reached the upstream transport")
	}

	first := make(chan error, 1)
	go func() { first <- srv.Close() }()

	// Wait until the first Close claimed the session and drained the counters:
	// from here on only the HTTP shutdown (blocked on the active handler) is
	// outstanding.
	deadline := time.Now().Add(5 * time.Second)
	for {
		srv.mu.Lock()
		drained := len(srv.pendingStops) == 0 && srv.inFlightStarts == 0
		srv.mu.Unlock()
		if drained {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first Close never drained the session counters")
		}
		time.Sleep(time.Millisecond)
	}

	second := make(chan error, 1)
	go func() { second <- srv.Close() }()
	select {
	case closeErr := <-second:
		t.Fatalf("second Close returned (%v) before the HTTP server shutdown finished", closeErr)
	case <-time.After(300 * time.Millisecond):
	}
	select {
	case closeErr := <-first:
		t.Fatalf("first Close returned (%v) before the HTTP server shutdown finished", closeErr)
	default:
	}

	close(release)
	for i, ch := range []chan error{first, second} {
		select {
		case closeErr := <-ch:
			if closeErr != nil {
				t.Fatalf("Close #%d after the handler released: %v", i+1, closeErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("Close #%d did not return after the handler released", i+1)
		}
	}
}
