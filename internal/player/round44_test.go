package player

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/preview"
)

func TestRound44FusionTargetMatchesHardSeek(t *testing.T) {
	video := &fakePlayable{ready: true, pos: 2 * time.Second}
	audio := &fakePlayable{ready: true, pos: 2 * time.Second}
	engine := NewFusionSyncEngine(video, audio)
	engine.SetOffsetMs(1500)
	engine.SetHomePodMode(true)
	now := time.Now()
	engine.nowFn = func() time.Time { return now }

	if target := engine.TargetAudioPosition(video.pos); target != 700*time.Millisecond {
		t.Fatalf("calibrated target=%s, want 700ms", target)
	}
	if _, corrected := engine.Step(); !corrected || audio.pos != 700*time.Millisecond {
		t.Fatalf("startup correction=%t, audio=%s, want 700ms", corrected, audio.pos)
	}
	now = now.Add(engine.initialGrace)
	video.pos = 4 * time.Second
	audio.pos = 500 * time.Millisecond
	target := engine.TargetAudioPosition(video.pos)
	if _, corrected := engine.Step(); !corrected || audio.pos != target || target != 2700*time.Millisecond {
		t.Fatalf("hard seek correction=%t, audio=%s, target=%s, want 2.7s", corrected, audio.pos, target)
	}
}

func TestRound44RelayRejectsCanceledStartWithoutOriginRequests(t *testing.T) {
	var requests atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:5,\ndemo-b.ts\n")
	}))
	defer origin.Close()

	dir := t.TempDir()
	invalid := filepath.Join(dir, "demo-a")
	if err := os.WriteFile(invalid, []byte("demo-a"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, ffmpeg string }{
		{"nonexistent", filepath.Join(dir, "demo-b")},
		{"invalid executable", invalid},
		{"real ffmpeg", preview.FindFFmpeg("")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.ffmpeg == "" {
				t.Skip("ffmpeg is unavailable")
			}
			r := NewRelayServer(false)
			defer r.Close()
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			opts := StreamOptions{
				URL: origin.URL + "/demo-a.php", ForceTransmux: true, FFmpegPath: tc.ffmpeg,
				HTTPClient: origin.Client(), DisableSystemProxy: true,
			}
			if s, err := r.StartSession(ctx, opts); s != nil || !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled FFmpeg start returned session=%v, error=%v", s != nil, err)
			}
			if s, err := r.StartHTTPProxySession(ctx, opts); s != nil || !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled HTTP proxy start returned session=%v, error=%v", s != nil, err)
			}
			if hit := requests.Load(); hit != 0 {
				t.Fatalf("canceled startup made %d origin requests", hit)
			}
			r.mu.RLock()
			defer r.mu.RUnlock()
			if r.srv != nil || len(r.sessions) != 0 {
				t.Fatal("canceled startup initialized the relay or registered a session")
			}
		})
	}
}

func TestRound44RelayCancellationDuringProbe(t *testing.T) {
	invalid := filepath.Join(t.TempDir(), "demo-a")
	if err := os.WriteFile(invalid, []byte("demo-a"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, proxy := range []bool{false, true} {
		name := "FFmpeg media probe"
		if proxy {
			name = "HLS proxy preselection"
		}
		t.Run(name, func(t *testing.T) {
			requested := make(chan struct{}, 1)
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requested <- struct{}{}
				<-r.Context().Done()
			}))
			defer origin.Close()
			r := NewRelayServer(false)
			defer r.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			opts := StreamOptions{
				URL: origin.URL + "/demo-a.php", ForceTransmux: !proxy, HLSPreselect: proxy,
				FFmpegPath: invalid, HTTPClient: origin.Client(), DisableSystemProxy: true,
			}
			start := r.StartSession
			if proxy {
				start = r.StartHTTPProxySession
			}
			result := make(chan error, 1)
			go func() {
				s, err := start(ctx, opts)
				if s != nil {
					s.Stop()
				}
				result <- err
			}()
			select {
			case <-requested:
				cancel()
			case err := <-result:
				t.Fatalf("startup returned before probing: %v", err)
			case <-ctx.Done():
				t.Fatal("origin probe was not requested")
			}
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("canceling origin probe returned %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("startup did not return after probe cancellation")
			}
			r.mu.RLock()
			defer r.mu.RUnlock()
			if len(r.sessions) != 0 {
				t.Fatal("canceled probe registered a relay session")
			}
		})
	}
}

func TestRound44RelayCancellationWhileWaitingForFFmpeg(t *testing.T) {
	ffmpeg := preview.FindFFmpeg("")
	if ffmpeg == "" {
		t.Skip("ffmpeg is unavailable")
	}
	for _, tc := range []struct {
		name string
		want error
	}{{"cancel", context.Canceled}, {"deadline", context.DeadlineExceeded}} {
		t.Run(tc.name, func(t *testing.T) {
			tempDir := t.TempDir()
			for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
				t.Setenv(name, tempDir)
			}
			requested := make(chan struct{}, 1)
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "video/mp4")
				if r.Method == http.MethodHead || r.Header.Get("Range") == "bytes=0-511" {
					return // Let the probe finish so cancellation targets the FFmpeg request.
				}
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				select {
				case requested <- struct{}{}:
				case <-r.Context().Done():
					return
				}
				<-r.Context().Done()
			}))
			defer origin.Close()
			r := NewRelayServer(false)
			defer r.Close()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			result := make(chan error, 1)
			go func() {
				s, err := r.StartSession(ctx, StreamOptions{
					URL: origin.URL + "/demo-a.mp4", ForceTransmux: true, FFmpegPath: ffmpeg,
					DisableSystemProxy: true, Headers: map[string]string{"Authorization": "sample-header"},
				})
				if s != nil {
					s.Stop()
				}
				result <- err
			}()
			select {
			case <-requested:
				if tc.want == context.Canceled {
					cancel()
				}
			case err := <-result:
				t.Fatalf("FFmpeg startup returned before opening the origin: %v", err)
			case <-ctx.Done():
				t.Fatal("FFmpeg did not reach the origin before the deadline")
			}
			select {
			case err := <-result:
				if !errors.Is(err, tc.want) {
					t.Fatalf("waiting for FFmpeg returned %v, want %v", err, tc.want)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("startup did not finish after FFmpeg was canceled")
			}
			r.mu.RLock()
			active := len(r.sessions)
			r.mu.RUnlock()
			if active != 0 {
				t.Errorf("canceled FFmpeg left %d sessions, including its upstream proxy", active)
			}
			if entries, err := os.ReadDir(tempDir); err != nil || len(entries) != 0 {
				t.Errorf("temporary HLS directory was not cleaned up: entries=%v error=%v", entries, err)
			}
		})
	}
}

func TestRound44RelayFlushesLiveMedia(t *testing.T) {
	packets := bytes.Repeat([]byte{0xff}, 3*188)
	copy(packets, []byte{0x47, 0x1f, 0xff, 0x10})
	copy(packets[188:], []byte{0x47, 0x1f, 0xff, 0x11})
	copy(packets[376:], []byte{0x47, 0x1f, 0xff, 0x12})
	sendNext := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(packets[:376])
		w.(http.Flusher).Flush()
		select {
		case <-sendNext:
			_, _ = w.Write(packets[376:])
			w.(http.Flusher).Flush()
		case <-r.Context().Done():
			return
		}
		<-r.Context().Done()
	}))
	defer origin.Close()

	r := NewRelayServer(false)
	defer r.Close()
	session, err := r.StartHTTPProxySession(t.Context(), StreamOptions{
		URL: origin.URL + "/demo-a.php", HTTPClient: origin.Client(), DisableSystemProxy: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Stop()
	if session.RelayMode != "hls-proxy" {
		t.Fatalf("relay mode=%q, want direct HTTP proxy", session.RelayMode)
	}

	client := *origin.Client()
	client.Timeout = 100 * time.Millisecond
	resp, err := client.Get(session.LocalURL)
	if err != nil {
		t.Fatalf("waiting for live response headers: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("live response status=%d headers=%v", resp.StatusCode, resp.Header)
	}
	got := make([]byte, len(packets))
	if _, err := io.ReadFull(resp.Body, got[:376]); err != nil {
		t.Fatalf("waiting for first two live packets: %v", err)
	}
	close(sendNext)
	if _, err := io.ReadFull(resp.Body, got[376:]); err != nil {
		t.Fatalf("waiting for subsequent live packet: %v", err)
	}
	if !bytes.Equal(got, packets) {
		t.Fatal("relayed MPEG-TS packets differ from the origin")
	}
}
