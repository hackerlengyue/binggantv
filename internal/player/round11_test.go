package player

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRound11FFmpegAndFFprobeDoNotLeakCredentialsAcrossRedirects(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}

	// Generate a tiny valid 1-second MPEG-TS clip using ffmpeg into memory.
	genCmd := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "color=c=blue:s=64x64:d=1",
		"-f", "lavfi", "-i", "anullsrc=r=44100:cl=mono",
		"-t", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac",
		"-f", "mpegts", "pipe:1",
	)
	tsBytes, err := genCmd.Output()
	if err != nil || len(tsBytes) == 0 {
		t.Skipf("could not generate test mpegts fixture: %v", err)
	}

	var mu sync.Mutex
	var targetHits int
	var leakedAuth, leakedProxyAuth, leakedCookie string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		targetHits++
		if v := r.Header.Get("Authorization"); v != "" {
			leakedAuth = v
		}
		if v := r.Header.Get("Proxy-Authorization"); v != "" {
			leakedProxyAuth = v
		}
		if v := r.Header.Get("Cookie"); v != "" {
			leakedCookie = v
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(tsBytes)
	}))
	defer targetSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/stream.ts", http.StatusFound)
	}))
	defer originSrv.Close()

	hdrs := map[string]string{
		"Authorization":       "Bearer super-secret",
		"Proxy-Authorization": "Basic c2VjcmV0",
		"Cookie":              "sid=abc123",
	}

	// 1. FFprobe with credentials across cross-port redirect.
	metrics, err := ProbeStreamInfoWithProxy(context.Background(), "", originSrv.URL+"/probe.ts", "TestProbe/1.0", hdrs, "", false)
	if err != nil {
		t.Fatalf("ProbeStreamInfoWithProxy: %v", err)
	}
	if metrics == nil || metrics.Width != 64 || metrics.Height != 64 {
		t.Fatalf("unexpected probe metrics: %+v", metrics)
	}

	// 2. FFmpeg HLS relay session with credentials across cross-port redirect.
	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartSession(context.Background(), StreamOptions{
		URL:           originSrv.URL + "/live.ts",
		Headers:       hdrs,
		UserAgent:     "TestFFmpeg/1.0",
		ForceTransmux: true,
		IsFinite:      true,
		Timeout:       10 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartSession ffmpeg-hls: %v", err)
	}
	sess.Stop()

	mu.Lock()
	defer mu.Unlock()
	if targetHits < 2 {
		t.Fatalf("expected both ffprobe and ffmpeg to hit redirected target, got %d hits", targetHits)
	}
	if leakedAuth != "" || leakedProxyAuth != "" || leakedCookie != "" {
		t.Fatalf("credentials leaked across redirect: auth=%q proxyAuth=%q cookie=%q", leakedAuth, leakedProxyAuth, leakedCookie)
	}
}

func TestRound11HTTPRelayDoesNotTruncateSlowMediaAtClientTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		flusher, _ := w.(http.Flusher)
		for i := 0; i < 4; i++ {
			_, _ = w.Write([]byte("CHUNK"))
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(60 * time.Millisecond)
		}
	}))
	defer srv.Close()

	// Inject a client with a tiny 80ms Timeout (simulating app's 15s default client).
	shortClient := &http.Client{Timeout: 80 * time.Millisecond}
	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartHTTPProxySession(context.Background(), StreamOptions{
		URL:        srv.URL + "/continuous.bin",
		HTTPClient: shortClient,
	})
	if err != nil {
		t.Fatalf("StartHTTPProxySession: %v", err)
	}
	defer sess.Stop()

	resp, err := http.Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("GET LocalURL: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(body) != "CHUNKCHUNKCHUNKCHUNK" {
		t.Fatalf("stream was truncated: got %q (len=%d), want 20 bytes", string(body), len(body))
	}
}

func TestRound11ExtensionlessHLSWithOctetStreamPreselectsAndRewrites(t *testing.T) {
	var segHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		switch r.URL.Path {
		case "/live":
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360\nlow\n#EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=1920x1080\nhigh\n")
		case "/high":
			_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:2.0,\nseg.ts\n")
		case "/seg.ts":
			segHits++
			_, _ = w.Write([]byte("SEGMENT_OK"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartSession(context.Background(), StreamOptions{
		URL:          srv.URL + "/live",
		HLSPreselect: true,
		PreferredDPI: DPIHigh,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Stop()

	if !strings.HasSuffix(sess.OriginalURL, "/high") {
		t.Fatalf("expected extensionless HLS preselect to pick /high, got %q", sess.OriginalURL)
	}

	resp, err := http.Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("GET LocalURL: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	text := string(raw)
	if !strings.Contains(text, "/proxy/") || strings.Contains(text, "\nseg.ts") {
		t.Fatalf("extensionless octet-stream playlist was not rewritten:\n%s", text)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "mpegurl") {
		t.Fatalf("expected mpegurl Content-Type after sniffing, got %q", ct)
	}
}

type fakeFusionPlayer struct {
	ready bool
	pos   time.Duration
	rate  float64
}

func (f *fakeFusionPlayer) Ready() bool             { return f.ready }
func (f *fakeFusionPlayer) Position() time.Duration { return f.pos }
func (f *fakeFusionPlayer) Play()                   {}
func (f *fakeFusionPlayer) Pause()                  {}
func (f *fakeFusionPlayer) Seek(d time.Duration)    { f.pos = d }
func (f *fakeFusionPlayer) SetRate(r float64)       { f.rate = r }

func TestRound11FusionPreservesSelectedPlaybackSpeed(t *testing.T) {
	v := &fakeFusionPlayer{ready: true, pos: 5 * time.Second, rate: 2.0}
	a := &fakeFusionPlayer{ready: true, pos: 5 * time.Second, rate: 2.0}
	fe := NewFusionSyncEngine(v, a)
	fe.SetBaseRate(2.0)

	now := time.Now()
	fe.nowFn = func() time.Time { return now }

	if _, corrected := fe.Step(); !corrected {
		t.Fatal("expected initial sync step to run")
	}
	if v.rate != 2.0 || a.rate != 2.0 {
		t.Fatalf("initial sync reset speed: video=%v audio=%v, want 2.0", v.rate, a.rate)
	}

	// Advance past initial grace with audio slightly ahead (300ms drift) -> audio should slow relative to 2.0x (1.9x).
	now = now.Add(3 * time.Second)
	a.pos = 5300 * time.Millisecond
	fe.Step()
	if a.rate <= 1.5 || a.rate >= 2.0 {
		t.Fatalf("expected micro-rate slowdown relative to 2.0x (~1.9x), got %v", a.rate)
	}

	// Once converged, speed should restore to 2.0x (not 1.0x).
	now = now.Add(3 * time.Second)
	a.pos = 5 * time.Second
	fe.Step()
	if v.rate != 2.0 || a.rate != 2.0 {
		t.Fatalf("post-correction speed reset: video=%v audio=%v, want 2.0", v.rate, a.rate)
	}
}
