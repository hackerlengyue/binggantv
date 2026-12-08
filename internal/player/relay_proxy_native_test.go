package player

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// nativeProxyHeaderLog captures the headers of the last upstream request a
// test origin received. The origin handler and the test goroutine run on
// different goroutines, so every read and write goes through the mutex.
type nativeProxyHeaderLog struct {
	mu     sync.Mutex
	header http.Header
}

func (l *nativeProxyHeaderLog) record(r *http.Request) {
	l.mu.Lock()
	l.header = r.Header.Clone()
	l.mu.Unlock()
}

func (l *nativeProxyHeaderLog) get(name string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.header == nil {
		return ""
	}
	return l.header.Get(name)
}

// nativeProxyGet fetches rawURL, reads the whole body and fails the test on
// any transport or read error.
func nativeProxyGet(t *testing.T, client *http.Client, rawURL string) (*http.Response, []byte) {
	t.Helper()
	resp, err := client.Get(rawURL)
	if err != nil {
		t.Fatalf("GET %s: %v", rawURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", rawURL, err)
	}
	return resp, body
}

// nativeProxyPlaylistURI returns the first URI line of a rewritten playlist
// resolved against base.
func nativeProxyPlaylistURI(t *testing.T, playlist, base string) string {
	t.Helper()
	baseURL, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse base %q: %v", base, err)
	}
	for _, line := range strings.Split(playlist, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		ref, err := url.Parse(line)
		if err != nil {
			t.Fatalf("parse playlist URI %q: %v", line, err)
		}
		return baseURL.ResolveReference(ref).String()
	}
	t.Fatalf("playlist has no URI line:\n%s", playlist)
	return ""
}

func TestNativeProxySessionStreamsMediaAndCountsBytes(t *testing.T) {
	payload := make([]byte, 4+188*8)
	copy(payload, []byte{0x47, 0x40, 0x11, 0x10})
	for i := 4; i < len(payload); i++ {
		payload[i] = byte(i)
	}
	var hits atomic.Int32
	var got nativeProxyHeaderLog
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		got.record(r)
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(payload)
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
		URL: origin.URL + "/live/demo.ts",
		Headers: map[string]string{
			"Authorization": "Bearer demo-token",
			"X-Provider":    "demo-provider",
		},
		UserAgent:          "KankanNative/1.0",
		Referer:            "https://provider.example/watch",
		DisableSystemProxy: true,
		HTTPClient:         origin.Client(),
	})
	if err != nil {
		t.Fatalf("StartNativeProxySession: %v", err)
	}
	defer sess.Stop()

	if sess.RelayMode != nativeProxyRelayMode {
		t.Fatalf("RelayMode = %q, want %q", sess.RelayMode, nativeProxyRelayMode)
	}
	if !strings.HasPrefix(sess.LocalURL, "http://127.0.0.1:") {
		t.Fatalf("LocalURL = %q, want a loopback URL", sess.LocalURL)
	}
	if want := "/proxy/" + sess.ID + "/stream"; !strings.Contains(sess.LocalURL, want) {
		t.Fatalf("LocalURL = %q, want it to contain %q", sess.LocalURL, want)
	}
	if sess.tempDir != "" {
		t.Fatalf("native proxy created HLS temp dir %q", sess.tempDir)
	}
	if sess.cmdDone != nil {
		t.Fatal("native proxy registered an FFmpeg process")
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("startup must not touch upstream, got %d request(s)", n)
	}

	client := origin.Client()
	resp, body := nativeProxyGet(t, client, sess.LocalURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "video/mp2t" {
		t.Fatalf("Content-Type = %q, want video/mp2t", ct)
	}
	if !bytes.Equal(body, payload) {
		t.Fatalf("relayed body differs from upstream (%d vs %d bytes)", len(body), len(payload))
	}
	if total := sess.TotalBytes(); total != int64(len(payload)) {
		t.Fatalf("TotalBytes = %d, want %d", total, len(payload))
	}
	if speed := sess.BytesPerSecond(); speed <= 0 {
		t.Fatalf("BytesPerSecond = %f, want a positive live rate", speed)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("upstream hits = %d, want 1", n)
	}

	// Same-origin requests keep every configured header, including credentials.
	for _, tc := range []struct{ name, want string }{
		{"Authorization", "Bearer demo-token"},
		{"X-Provider", "demo-provider"},
		{"User-Agent", "KankanNative/1.0"},
		{"Referer", "https://provider.example/watch"},
	} {
		if value := got.get(tc.name); value != tc.want {
			t.Fatalf("same-origin request header %s = %q, want %q", tc.name, value, tc.want)
		}
	}
}

func TestNativeProxySessionStripsCredentialsAcrossOriginRedirect(t *testing.T) {
	payload := bytes.Repeat([]byte{0x47, 0x02, 0x03, 0x04}, 64)
	var bHits atomic.Int32
	var bGot nativeProxyHeaderLog
	mediaHost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bHits.Add(1)
		bGot.record(r)
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(payload)
	}))
	defer mediaHost.Close()

	var aHits atomic.Int32
	entry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aHits.Add(1)
		http.Redirect(w, r, mediaHost.URL+"/media.ts", http.StatusFound)
	}))
	defer entry.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL: entry.URL + "/entry",
		Headers: map[string]string{
			"Authorization": "Bearer secret",
			"Cookie":        "session=demo-cookie",
			"X-Provider":    "demo-provider",
		},
		UserAgent:          "KankanNative/1.0",
		Referer:            "https://provider.example/watch",
		DisableSystemProxy: true,
		HTTPClient:         entry.Client(),
	})
	if err != nil {
		t.Fatalf("StartNativeProxySession: %v", err)
	}
	defer sess.Stop()

	client := entry.Client()
	resp, body := nativeProxyGet(t, client, sess.LocalURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after cross-origin redirect", resp.StatusCode)
	}
	if !bytes.Equal(body, payload) {
		t.Fatal("redirected media body differs from upstream")
	}
	if a, b := aHits.Load(), bHits.Load(); a != 1 || b != 1 {
		t.Fatalf("hits entry=%d media=%d, want 1 and 1", a, b)
	}

	for _, name := range []string{"Authorization", "Cookie", "X-Provider", "Referer"} {
		if value := bGot.get(name); value != "" {
			t.Fatalf("cross-origin redirect leaked %s = %q", name, value)
		}
	}
	// User-Agent is cross-origin safe and must survive the hop.
	if ua := bGot.get("User-Agent"); ua != "KankanNative/1.0" {
		t.Fatalf("cross-origin User-Agent = %q, want KankanNative/1.0", ua)
	}
}

func TestNativeProxySessionRewritesHLSPlaylist(t *testing.T) {
	const master = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=1280x720\nv1/index.m3u8\n"
	const media = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:2.0,\nseg1.ts\n#EXT-X-ENDLIST\n"
	segment := bytes.Repeat([]byte{0x47, 0x1f, 0xff, 0x10}, 47)

	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/live/master.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, master)
		case "/live/v1/index.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, media)
		case "/live/v1/seg1.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(segment)
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL:                origin.URL + "/live/master.m3u8",
		DisableSystemProxy: true,
		HTTPClient:         origin.Client(),
	})
	if err != nil {
		t.Fatalf("StartNativeProxySession: %v", err)
	}
	defer sess.Stop()

	if !strings.HasSuffix(strings.SplitN(sess.LocalURL, "?", 2)[0], "stream.m3u8") {
		t.Fatalf("LocalURL = %q, want a .m3u8 local endpoint", sess.LocalURL)
	}

	client := origin.Client()
	masterResp, masterBody := nativeProxyGet(t, client, sess.LocalURL)
	if ct := masterResp.Header.Get("Content-Type"); ct != "application/vnd.apple.mpegurl" {
		t.Fatalf("master Content-Type = %q, want application/vnd.apple.mpegurl", ct)
	}
	if strings.Contains(string(masterBody), "v1/index.m3u8") {
		t.Fatalf("master playlist was not rewritten:\n%s", masterBody)
	}
	if !strings.Contains(string(masterBody), "/proxy/"+sess.ID+"/") {
		t.Fatalf("master playlist does not point back through the relay:\n%s", masterBody)
	}
	variantURL := nativeProxyPlaylistURI(t, string(masterBody), sess.LocalURL)

	variantResp, variantBody := nativeProxyGet(t, client, variantURL)
	if ct := variantResp.Header.Get("Content-Type"); ct != "application/vnd.apple.mpegurl" {
		t.Fatalf("variant Content-Type = %q, want application/vnd.apple.mpegurl", ct)
	}
	if strings.Contains(string(variantBody), "seg1.ts") {
		t.Fatalf("variant playlist was not rewritten:\n%s", variantBody)
	}
	segmentURL := nativeProxyPlaylistURI(t, string(variantBody), variantURL)

	segResp, segBody := nativeProxyGet(t, client, segmentURL)
	if segResp.StatusCode != http.StatusOK {
		t.Fatalf("segment status = %d, want 200", segResp.StatusCode)
	}
	if !bytes.Equal(segBody, segment) {
		t.Fatalf("relayed segment differs from upstream (%d vs %d bytes)", len(segBody), len(segment))
	}
	if n := hits.Load(); n != 3 {
		t.Fatalf("upstream hits = %d, want 3 (master, variant, segment)", n)
	}
	if total := sess.TotalBytes(); total <= int64(len(segment)) {
		t.Fatalf("TotalBytes = %d, want playlist bytes plus the %d-byte segment", total, len(segment))
	}
}

func TestNativeProxySessionForwardsRangeForSeeking(t *testing.T) {
	media := make([]byte, 4096)
	for i := range media {
		media[i] = byte(i % 251)
	}
	var gotRange atomic.Value
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		gotRange.Store(rng)
		if rng != "bytes=100-199" {
			http.Error(w, "unexpected range", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", "bytes 100-199/4096")
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(media[100:200])
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL:                origin.URL + "/movie.mp4",
		DisableSystemProxy: true,
		HTTPClient:         origin.Client(),
	})
	if err != nil {
		t.Fatalf("StartNativeProxySession: %v", err)
	}
	defer sess.Stop()

	req, err := http.NewRequest(http.MethodGet, sess.LocalURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=100-199")
	resp, err := origin.Client().Do(req)
	if err != nil {
		t.Fatalf("ranged GET: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read ranged body: %v", err)
	}
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", resp.StatusCode)
	}
	if cr := resp.Header.Get("Content-Range"); cr != "bytes 100-199/4096" {
		t.Fatalf("Content-Range = %q", cr)
	}
	if !bytes.Equal(body, media[100:200]) {
		t.Fatalf("ranged body differs (%d bytes)", len(body))
	}
	if rng, _ := gotRange.Load().(string); rng != "bytes=100-199" {
		t.Fatalf("upstream Range = %q, want bytes=100-199", rng)
	}
	if total := sess.TotalBytes(); total != 100 {
		t.Fatalf("TotalBytes = %d, want 100", total)
	}
}

func TestNativeProxySessionRoutesThroughCustomProxy(t *testing.T) {
	payload := bytes.Repeat([]byte{0x47, 0x40, 0x00, 0x10}, 188)
	var mu sync.Mutex
	var proxied []string
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		proxied = append(proxied, r.Method+" "+r.URL.String())
		mu.Unlock()
		if r.URL.Host != "origin.invalid" || r.URL.Path != "/live/channel.ts" {
			http.Error(w, "unexpected target", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(payload)
	}))
	defer proxySrv.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL:      "http://origin.invalid/live/channel.ts",
		ProxyURL: proxySrv.URL,
	})
	if err != nil {
		t.Fatalf("StartNativeProxySession: %v", err)
	}
	defer sess.Stop()

	localClient := &http.Client{Transport: &http.Transport{}}
	resp, body := nativeProxyGet(t, localClient, sess.LocalURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if !bytes.Equal(body, payload) {
		t.Fatal("proxied body differs from the fake proxy payload")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(proxied) != 1 || proxied[0] != "GET http://origin.invalid/live/channel.ts" {
		t.Fatalf("custom proxy saw %v, want a single GET of the absolute upstream URL", proxied)
	}
}

// FFmpeg and FFprobe supply their own flags, so handle their invocations
// before the testing package parses the command line.
func TestMain(m *testing.M) {
	if os.Getenv("KANKAN_PLAYER_TEST_FAKE_HLS_FFMPEG") == "1" {
		_ = os.WriteFile("seg_00000.ts", bytes.Repeat([]byte{0x47, 0x1f, 0xff, 0x10}, 47), 0o600)
		_ = os.WriteFile("index.m3u8", []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg_00000.ts\n"), 0o600)
		time.Sleep(time.Hour)
		os.Exit(0)
	}
	if diagnostic := os.Getenv("KANKAN_PLAYER_TEST_TOOL_STDERR"); diagnostic != "" {
		_, _ = io.WriteString(os.Stderr, diagnostic)
		os.Exit(1)
	}
	if marker := os.Getenv("KANKAN_PLAYER_TEST_TOOL_MARKER"); marker != "" {
		if err := os.WriteFile(marker, []byte(strings.Join(os.Args[1:], "\n")), 0o600); err != nil {
			panic(err)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestNativeProxySessionNeverSpawnsFFmpegOrProbes(t *testing.T) {
	tool, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "media-tool-ran")
	t.Setenv("KANKAN_PLAYER_TEST_TOOL_MARKER", marker)
	if FindFFmpeg(tool) != tool || FindFFprobe(tool) != tool {
		t.Fatalf("media tool override was not selected: %q", tool)
	}
	// Prove an actual child launch records the marker on this filesystem.
	if err := exec.CommandContext(t.Context(), tool, "-version").Run(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	payload := bytes.Repeat([]byte{0x47, 0x1f, 0xff, 0x10}, 47)
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(payload)
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL:                origin.URL + "/live.ts",
		FFmpegPath:         tool,
		FFprobePath:        tool,
		DisableSystemProxy: true,
		HTTPClient:         origin.Client(),
	})
	if err != nil {
		t.Fatalf("StartNativeProxySession: %v", err)
	}
	defer sess.Stop()

	assertUnspawned := func(when string) {
		t.Helper()
		if args, err := os.ReadFile(marker); err == nil {
			t.Fatalf("media tool ran during %s with arguments %q", when, args)
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	assertUnspawned("startup")
	if n := hits.Load(); n != 0 {
		t.Fatalf("startup probed upstream %d time(s)", n)
	}
	if sess.tempDir != "" || sess.cmdDone != nil {
		t.Fatalf("startup allocated FFmpeg state: tempDir=%q cmdDone=%v", sess.tempDir, sess.cmdDone != nil)
	}

	_, body := nativeProxyGet(t, origin.Client(), sess.LocalURL)
	if !bytes.Equal(body, payload) {
		t.Fatal("relayed body differs from upstream")
	}
	sess.Stop()
	assertUnspawned("playback or shutdown")
	if n := hits.Load(); n != 1 {
		t.Fatalf("upstream hits = %d, want exactly 1", n)
	}
}

func TestNativeProxySessionStopClosesInFlightStream(t *testing.T) {
	first := bytes.Repeat([]byte{0x47, 0x40, 0x11, 0x10}, 4096)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(first)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL:                origin.URL + "/live.php",
		DisableSystemProxy: true,
		HTTPClient:         origin.Client(),
	})
	if err != nil {
		t.Fatalf("StartNativeProxySession: %v", err)
	}

	client := origin.Client()
	resp, err := client.Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("open live stream: %v", err)
	}
	defer resp.Body.Close()
	got := make([]byte, len(first))
	if _, err := io.ReadFull(resp.Body, got); err != nil {
		t.Fatalf("read first live chunk: %v", err)
	}
	if !bytes.Equal(got, first) {
		t.Fatal("live chunk differs from upstream")
	}

	sess.Stop()

	drained := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(resp.Body)
		drained <- err
	}()
	select {
	case <-drained:
	case <-time.After(3 * time.Second):
		t.Fatal("stopping the native proxy session did not close the in-flight stream")
	}

	// The stopped session is detached: the local endpoint must refuse new requests.
	dead, deadErr := client.Get(sess.LocalURL)
	if deadErr == nil {
		defer dead.Body.Close()
		if dead.StatusCode != http.StatusNotFound {
			t.Fatalf("stopped session endpoint status = %d, want 404", dead.StatusCode)
		}
	}
}

func TestNativeProxySessionRejectsUnservableInputs(t *testing.T) {
	relay := NewRelayServer(false)
	defer relay.Close()

	const httpBase = "http://origin.example/live.ts"
	cases := []struct {
		name   string
		mutate func(*StreamOptions)
		want   string
	}{
		{"empty", func(o *StreamOptions) { o.URL = "" }, "播放地址为空"},
		{"rtsp", func(o *StreamOptions) { o.URL = "rtsp://camera.example/live" }, "rtsp://"},
		{"rtmp", func(o *StreamOptions) { o.URL = "rtmp://edge.example/live" }, "rtmp://"},
		{"udp", func(o *StreamOptions) { o.URL = "udp://239.0.0.1:5000" }, "udp://"},
		{"file-uri", func(o *StreamOptions) { o.URL = "file:///tmp/demo.ts" }, "file://"},
		{"local-path", func(o *StreamOptions) { o.URL = "/tmp/demo.ts" }, "本地文件"},
		{"http missing host", func(o *StreamOptions) { o.URL = "http://" }, "格式无效"},
		{"http with space", func(o *StreamOptions) { o.URL = "http://exa mple.com/live.ts" }, "格式无效"},
		{"http empty port", func(o *StreamOptions) { o.URL = "http://example.com:/live.ts" }, "格式无效"},
		{"fusion-audio", func(o *StreamOptions) { o.FusionAudioURL = "http://audio.example/a.aac" }, "FFmpeg"},
		{"transcode", func(o *StreamOptions) { o.TranscodeVideo = true }, "FFmpeg"},
		{"deinterlace", func(o *StreamOptions) { o.AutoDeinterlace = true }, "FFmpeg"},
		{"audio-delay", func(o *StreamOptions) { o.AudioDelayMs = 250 }, "FFmpeg"},
		{"explicit-audio-track", func(o *StreamOptions) { o.ExplicitAudioTrack = true }, "FFmpeg"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := StreamOptions{URL: httpBase}
			tc.mutate(&opts)
			sess, err := relay.StartNativeProxySession(t.Context(), opts)
			if sess != nil {
				sess.Stop()
				t.Fatalf("session = %+v, want nil", sess)
			}
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to mention %q", err, tc.want)
			}
			if mode := FailedRelayMode(err); mode != nativeProxyRelayMode {
				t.Fatalf("FailedRelayMode = %q, want %q", mode, nativeProxyRelayMode)
			}
			var startErr *RelayStartError
			if !errors.As(err, &startErr) {
				t.Fatalf("error %v is not a *RelayStartError", err)
			}
		})
	}
}

func TestNativeProxySessionStartupCancellation(t *testing.T) {
	relay := NewRelayServer(false)
	defer relay.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	sess, err := relay.StartNativeProxySession(ctx, SessionRequest{URL: "http://origin.example/live.ts"})
	if sess != nil {
		sess.Stop()
		t.Fatalf("session = %+v, want nil", sess)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

func TestNativeProxySessionRejectsClosedRelay(t *testing.T) {
	relay := NewRelayServer(false)
	if err := relay.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{URL: "http://origin.example/live.ts"})
	if sess != nil {
		t.Fatalf("session = %+v, want nil", sess)
	}
	if !errors.Is(err, errRelayServerClosed) {
		t.Fatalf("error = %v, want errRelayServerClosed", err)
	}
	if mode := FailedRelayMode(err); mode != nativeProxyRelayMode {
		t.Fatalf("FailedRelayMode = %q, want %q", mode, nativeProxyRelayMode)
	}
}

func TestNeedsNativeProxyRelay(t *testing.T) {
	cases := []struct {
		name       string
		rawURL     string
		proxyURL   string
		disableSys bool
		headers    map[string]string
		want       bool
	}{
		{
			name:     "http with custom proxy",
			rawURL:   "http://provider.example/live.m3u8",
			proxyURL: "socks5://127.0.0.1:1080",
			want:     true,
		},
		{
			name:       "https with disable system proxy",
			rawURL:     "https://provider.example/live.ts",
			disableSys: true,
			want:       true,
		},
		{
			name:    "http with authorization",
			rawURL:  "http://provider.example/live.ts",
			headers: map[string]string{"Authorization": "Bearer token"},
			want:    true,
		},
		{
			name:    "http with lowercase cookie",
			rawURL:  "http://provider.example/live.ts",
			headers: map[string]string{"cookie": "session=demo-cookie"},
			want:    true,
		},
		{
			name:    "http with custom api key",
			rawURL:  "http://provider.example/live.ts",
			headers: map[string]string{"X-API-Key": "custom-provider-key"},
			want:    true,
		},
		{
			name:   "plain http with user agent and referer",
			rawURL: "http://provider.example/live.m3u8",
			headers: map[string]string{
				"User-Agent": "KankanNative/1.0",
				"Referer":    "https://provider.example/",
			},
			want: false,
		},
		{
			name:    "http with empty authorization value",
			rawURL:  "http://provider.example/live.ts",
			headers: map[string]string{"Authorization": "   "},
			want:    false,
		},
		{
			name:    "http with only cross-origin safe headers",
			rawURL:  "https://provider.example/live.ts",
			headers: map[string]string{"Accept": "*/*", "Range": "bytes=0-", "Cache-Control": "no-cache"},
			want:    false,
		},
		{
			name:     "rtsp never relayed",
			rawURL:   "rtsp://camera.example/live",
			proxyURL: "socks5://127.0.0.1:1080",
			want:     false,
		},
		{
			name:       "rtmp never relayed",
			rawURL:     "rtmp://edge.example/live",
			disableSys: true,
			want:       false,
		},
		{
			name:   "udp never relayed",
			rawURL: "udp://239.0.0.1:5000",
			want:   false,
		},
		{
			name:   "rtp never relayed",
			rawURL: "rtp://239.0.0.1:5000",
			want:   false,
		},
		{
			name:   "srt never relayed",
			rawURL: "srt://stream.example:9000",
			want:   false,
		},
		{
			name:    "local file never relayed",
			rawURL:  "file:///tmp/demo.mp4",
			headers: map[string]string{"Authorization": "Bearer token"},
			want:    false,
		},
		{
			name:   "empty url",
			rawURL: "   ",
			want:   false,
		},
		{
			name:     "whitespace is trimmed",
			rawURL:   "  http://provider.example/live.ts  ",
			proxyURL: "  ",
			want:     false,
		},
		{
			name:     "uppercase scheme with proxy",
			rawURL:   "HTTPS://provider.example/live.ts",
			proxyURL: "http://127.0.0.1:8080",
			want:     true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// macOS keeps direct native playback, so these credential and
			// proxy conditions are the only relay triggers there. Windows and
			// Linux relay every non-owned HTTP(S) target; that policy is
			// covered explicitly by TestNeedsNativeProxyRelayForOSPolicy.
			if got := needsNativeProxyRelayForOS("darwin", tc.rawURL, tc.proxyURL, tc.disableSys, tc.headers); got != tc.want {
				t.Fatalf("NeedsNativeProxyRelay(%q, %q, %v, %v) = %v, want %v",
					tc.rawURL, tc.proxyURL, tc.disableSys, tc.headers, got, tc.want)
			}
		})
	}
}

func TestNeedsNativeProxyRelayForOSPolicy(t *testing.T) {
	const relayURL = "http://127.0.0.1:8080/proxy/a/stream.ts"
	cases := []struct {
		name    string
		goos    string
		rawURL  string
		proxy   string
		disable bool
		headers map[string]string
		want    bool
	}{
		{name: "windows non-owned http", goos: "windows", rawURL: "http://provider.example/live.ts", want: true},
		{name: "windows non-owned https", goos: "windows", rawURL: "https://provider.example/live.m3u8", want: true},
		{name: "linux non-owned http", goos: "linux", rawURL: "http://provider.example/live.ts", want: true},
		{name: "linux non-owned https", goos: "linux", rawURL: "https://provider.example/live.m3u8", want: true},
		{name: "darwin plain direct", goos: "darwin", rawURL: "https://provider.example/live.ts", want: false},
		{name: "darwin custom proxy", goos: "darwin", rawURL: "https://provider.example/live.ts", proxy: "socks5://127.0.0.1:1080", want: true},
		{name: "darwin disable system proxy", goos: "darwin", rawURL: "https://provider.example/live.ts", disable: true, want: true},
		{name: "windows owned relay", goos: "windows", rawURL: relayURL, want: false},
		{name: "linux owned relay", goos: "linux", rawURL: relayURL, want: false},
		{name: "linux relay-shaped non-loopback", goos: "linux", rawURL: "http://provider.example/proxy/a/stream.ts", want: true},
		{name: "windows owned relay with credential", goos: "windows", rawURL: relayURL, headers: map[string]string{"Authorization": "Bearer token"}, want: true},
		{name: "linux owned relay with credential", goos: "linux", rawURL: relayURL, headers: map[string]string{"Authorization": "Bearer token"}, want: true},
		{name: "windows rtsp never relayed", goos: "windows", rawURL: "rtsp://camera.example/live", want: false},
		{name: "linux rtsp never relayed", goos: "linux", rawURL: "rtsp://camera.example/live", want: false},
		{name: "linux local file never relayed", goos: "linux", rawURL: "file:///tmp/demo.mp4", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NeedsNativeProxyRelayForOS(tc.goos, tc.rawURL, tc.proxy, tc.disable, tc.headers); got != tc.want {
				t.Fatalf("NeedsNativeProxyRelayForOS(%q, %q) = %v, want %v", tc.goos, tc.rawURL, got, tc.want)
			}
		})
	}
}

// contentLengthCheckingWriter mirrors net/http's server-side enforcement: a
// Write that would exceed the declared Content-Length fails with
// http.ErrContentLength and its bytes are dropped, exactly as the real server
// truncates the response.
type contentLengthCheckingWriter struct {
	header   http.Header
	status   int
	body     bytes.Buffer
	writeErr error
}

func (w *contentLengthCheckingWriter) Header() http.Header { return w.header }

func (w *contentLengthCheckingWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}

func (w *contentLengthCheckingWriter) Write(p []byte) (int, error) {
	if declared := w.header.Get("Content-Length"); declared != "" {
		limit, err := strconv.ParseInt(declared, 10, 64)
		if err != nil || int64(w.body.Len()+len(p)) > limit {
			w.writeErr = http.ErrContentLength
			return 0, http.ErrContentLength
		}
	}
	return w.body.Write(p)
}

// TestWritePreOpenProbeResultContentLengthTracksParkedPrefix pins the fix for a
// stale probe Content-Length: executeProxyRequest freezes probeHeader while
// the parked prefix is still the sniffed slice, but a concurrent range request
// can drive runSpool to append more bytes before the probe handler writes the
// cached result. The declared length must describe the bytes actually written,
// or net/http truncates the probe with http.ErrContentLength.
func TestWritePreOpenProbeResultContentLengthTracksParkedPrefix(t *testing.T) {
	initial := bytes.Repeat([]byte("i"), 564)
	entry := &preOpenCachedResponse{
		isParked: true,
		probeHeader: http.Header{
			"Content-Type":                     {"video/mp4"},
			"Content-Length":                   {strconv.Itoa(len(initial))},
			"X-Kankan-Upstream-Content-Length": {"4096"},
		},
		parkedPrefix: append([]byte(nil), initial...),
	}
	// serveSpoolRange starts runSpool for a parked range request; the spool
	// grows parkedPrefix past the frozen probe length.
	entry.mu.Lock()
	entry.parkedPrefix = append(entry.parkedPrefix, bytes.Repeat([]byte("s"), 4096-len(initial))...)
	entry.mu.Unlock()

	w := &contentLengthCheckingWriter{header: make(http.Header)}
	(&Session{}).writePreOpenProbeResult(w, entry)

	if w.writeErr != nil {
		t.Fatalf("probe write = %v, want nil", w.writeErr)
	}
	if w.status != http.StatusOK {
		t.Fatalf("probe status = %d, want 200", w.status)
	}
	if got, want := w.header.Get("Content-Length"), strconv.Itoa(len(entry.parkedPrefix)); got != want {
		t.Fatalf("Content-Length = %q, want %q", got, want)
	}
	if !bytes.Equal(w.body.Bytes(), entry.parkedPrefix) {
		t.Fatalf("probe body = %d bytes, want the full %d-byte parked prefix", w.body.Len(), len(entry.parkedPrefix))
	}
	if got := w.header.Get("X-Kankan-Upstream-Content-Length"); got != "4096" {
		t.Fatalf("upstream Content-Length header = %q, want 4096", got)
	}
}

func TestPreOpenCacheBypassesLLHLSDirectivesAndDifferingQuery(t *testing.T) {
	for _, tc := range []struct {
		name      string
		extra     string
		wantSeq   int
		wantHits  int32
		wantQuery string
	}{
		{
			name:      "blocking msn directive",
			extra:     "_HLS_msn=2",
			wantSeq:   2,
			wantHits:  2,
			wantQuery: "_HLS_msn=2",
		},
		{
			name:      "blocking part directive",
			extra:     "_HLS_msn=2&_HLS_part=1",
			wantSeq:   2,
			wantHits:  2,
			wantQuery: "_HLS_msn=2&_HLS_part=1",
		},
		{
			name:      "delta skip directive",
			extra:     "_HLS_skip=YES",
			wantSeq:   2,
			wantHits:  2,
			wantQuery: "_HLS_skip=YES",
		},
		{
			name:      "differing query parameter",
			extra:     "reload=2",
			wantSeq:   2,
			wantHits:  2,
			wantQuery: "",
		},
		{
			name:      "matching probed query reuses cache",
			extra:     "",
			wantSeq:   1,
			wantHits:  1,
			wantQuery: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			var lastRawQuery atomic.Value
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seq := int(hits.Add(1))
				lastRawQuery.Store(r.URL.RawQuery)
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:9\n#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES,CAN-SKIP-UNTIL=12.0\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXTINF:2.0,\nseg-%d.ts\n", seq, seq)
			}))
			t.Cleanup(origin.Close)

			relay := NewRelayServer(false)
			defer relay.Close()

			sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
				URL:                origin.URL + "/live/ll.m3u8",
				DisableSystemProxy: true,
				HTTPClient:         origin.Client(),
			})
			if err != nil {
				t.Fatalf("StartNativeProxySession: %v", err)
			}
			defer sess.Stop()

			client := origin.Client()
			sess.BeginPreOpenProbe()
			_, probeBody := nativeProxyGet(t, client, sess.LocalURL)
			sess.EndPreOpenProbe()

			if !strings.Contains(string(probeBody), "#EXT-X-MEDIA-SEQUENCE:1\n") {
				t.Fatalf("probe playlist missing sequence 1:\n%s", probeBody)
			}
			if got := hits.Load(); got != 1 {
				t.Fatalf("origin hits after probe = %d, want 1", got)
			}

			targetURL := sess.LocalURL
			if tc.extra != "" {
				targetURL += "&" + tc.extra
			}
			_, nextBody := nativeProxyGet(t, client, targetURL)
			wantTag := fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:%d\n", tc.wantSeq)
			if !strings.Contains(string(nextBody), wantTag) {
				t.Fatalf("reload body for %q missing %q:\n%s", tc.extra, strings.TrimSpace(wantTag), nextBody)
			}
			if got := hits.Load(); got != tc.wantHits {
				t.Fatalf("origin hits = %d, want %d", got, tc.wantHits)
			}
			if tc.wantQuery != "" {
				gotQ, _ := lastRawQuery.Load().(string)
				if gotQ != tc.wantQuery {
					t.Fatalf("origin forwarded RawQuery = %q, want %q", gotQ, tc.wantQuery)
				}
			}
			// After an LL-HLS directive reload advances past sequence 1, a later
			// plain recovery reload without directives must not regress to the
			// stale pre-open cached sequence 1 either.
			if strings.HasPrefix(tc.extra, "_HLS_") {
				_, plainBody := nativeProxyGet(t, client, sess.LocalURL)
				if !strings.Contains(string(plainBody), "#EXT-X-MEDIA-SEQUENCE:3\n") {
					t.Fatalf("post-directive plain reload regressed to stale cached sequence:\n%s", plainBody)
				}
			}
		})
	}
}

func TestPreOpenInFlightProbeDoesNotRegressAfterConcurrentLLHLSDirective(t *testing.T) {
	probeEntered := make(chan struct{})
	releaseProbe := make(chan struct{})
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seq := int(hits.Add(1))
		if seq == 1 {
			close(probeEntered)
			<-releaseProbe
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:9\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXTINF:2.0,\nseg-%d.ts\n", seq, seq)
	}))
	t.Cleanup(origin.Close)

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
		URL:                origin.URL + "/live/ll.m3u8",
		DisableSystemProxy: true,
		HTTPClient:         origin.Client(),
	})
	if err != nil {
		t.Fatalf("StartNativeProxySession: %v", err)
	}
	defer sess.Stop()

	client := origin.Client()
	sess.BeginPreOpenProbe()

	type probeRes struct {
		body []byte
	}
	probeDone := make(chan probeRes, 1)
	go func() {
		_, b := nativeProxyGet(t, client, sess.LocalURL)
		probeDone <- probeRes{body: b}
	}()

	<-probeEntered

	// While the initial pre-open probe is still in flight at seq 1, an LL-HLS
	// directive request arrives and returns seq 2.
	_, dirBody := nativeProxyGet(t, client, sess.LocalURL+"&_HLS_msn=2")
	if !strings.Contains(string(dirBody), "#EXT-X-MEDIA-SEQUENCE:2\n") {
		t.Fatalf("LL-HLS directive request did not return seq 2:\n%s", dirBody)
	}

	// Release the in-flight seq 1 probe response. Neither the waiting probe
	// request nor a subsequent plain GET may regress to seq 1.
	close(releaseProbe)
	res := <-probeDone
	if strings.Contains(string(res.body), "#EXT-X-MEDIA-SEQUENCE:1\n") {
		t.Fatalf("in-flight pre-open probe regressed to stale seq 1 after LL-HLS seq 2:\n%s", res.body)
	}
	sess.EndPreOpenProbe()

	_, plainBody := nativeProxyGet(t, client, sess.LocalURL)
	if strings.Contains(string(plainBody), "#EXT-X-MEDIA-SEQUENCE:1\n") {
		t.Fatalf("post-probe plain reload regressed to stale seq 1:\n%s", plainBody)
	}
}

func TestPreOpenBlockingLLHLSDirectivePreventsRecachingSequence1(t *testing.T) {
	dirEntered := make(chan struct{})
	releaseDir := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		if r.URL.Query().Get("_HLS_msn") == "2" {
			close(dirEntered)
			<-releaseDir
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:9\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:2\n#EXTINF:2.0,\nseg-2.ts\n")
			return
		}
		select {
		case <-releaseDir:
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:9\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:2\n#EXTINF:2.0,\nseg-2.ts\n")
		default:
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:9\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:1\n#EXTINF:2.0,\nseg-1.ts\n")
		}
	}))
	t.Cleanup(origin.Close)

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
		URL:                origin.URL + "/live/ll.m3u8",
		DisableSystemProxy: true,
		HTTPClient:         origin.Client(),
	})
	if err != nil {
		t.Fatalf("StartNativeProxySession: %v", err)
	}
	defer sess.Stop()

	client := origin.Client()
	sess.BeginPreOpenProbe()
	_, probe1 := nativeProxyGet(t, client, sess.LocalURL)
	if !strings.Contains(string(probe1), "#EXT-X-MEDIA-SEQUENCE:1\n") {
		t.Fatalf("initial probe did not return seq 1:\n%s", probe1)
	}

	// Start a blocking _HLS_msn=2 directive request; it retires tok on entry.
	dirDone := make(chan []byte, 1)
	go func() {
		_, b := nativeProxyGet(t, client, sess.LocalURL+"&_HLS_msn=2")
		dirDone <- b
	}()
	<-dirEntered

	// While _HLS_msn=2 is still waiting and preOpenProbeActive is still true,
	// a plain GET arrives; it must NOT re-populate preOpenCache with seq 1.
	_, _ = nativeProxyGet(t, client, sess.LocalURL)

	// Release _HLS_msn=2 (returns seq 2) and end probe phase.
	close(releaseDir)
	dirBody := <-dirDone
	if !strings.Contains(string(dirBody), "#EXT-X-MEDIA-SEQUENCE:2\n") {
		t.Fatalf("blocking _HLS_msn=2 did not return seq 2:\n%s", dirBody)
	}
	sess.EndPreOpenProbe()

	// Next plain GET must NOT receive a re-cached seq 1.
	_, nextPlain := nativeProxyGet(t, client, sess.LocalURL)
	if strings.Contains(string(nextPlain), "#EXT-X-MEDIA-SEQUENCE:1\n") {
		t.Fatalf("plain GET after blocking _HLS_msn=2 returned re-cached seq 1:\n%s", nextPlain)
	}
}

func TestPreOpenRetiredUnfinishedProbeDoesNotStallPlainGETAndMarksCompletedInvalidated(t *testing.T) {
	probeEntered := make(chan struct{})
	releaseProbe := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		if r.URL.Query().Get("_HLS_msn") == "2" {
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:9\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:2\n#EXTINF:2.0,\nseg-2.ts\n")
			return
		}
		select {
		case <-probeEntered:
			// Subsequent plain GET after directive must reach origin immediately while probe 1 is still blocked.
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:9\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:3\n#EXTINF:2.0,\nseg-3.ts\n")
		default:
			close(probeEntered)
			<-releaseProbe
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:9\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:1\n#EXTINF:2.0,\nseg-1.ts\n")
		}
	}))
	t.Cleanup(origin.Close)

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
		URL:                origin.URL + "/live/ll.m3u8",
		DisableSystemProxy: true,
		HTTPClient:         origin.Client(),
	})
	if err != nil {
		t.Fatalf("StartNativeProxySession: %v", err)
	}
	defer sess.Stop()

	client := origin.Client()
	sess.BeginPreOpenProbe()

	probeDone := make(chan []byte, 1)
	go func() {
		_, b := nativeProxyGet(t, client, sess.LocalURL)
		probeDone <- b
	}()
	<-probeEntered

	// Directive retires the token while probe 1 is still unfinished, returning seq 2.
	_, dirBody := nativeProxyGet(t, client, sess.LocalURL+"&_HLS_msn=2")
	if !strings.Contains(string(dirBody), "#EXT-X-MEDIA-SEQUENCE:2\n") {
		t.Fatalf("directive did not return seq 2:\n%s", dirBody)
	}
	sess.EndPreOpenProbe()

	// A plain GET arriving while probe 1 is STILL blocked must reach origin immediately
	// without stalling on probe 1's ready channel.
	plainDone := make(chan []byte, 1)
	go func() {
		_, b := nativeProxyGet(t, client, sess.LocalURL)
		plainDone <- b
	}()
	select {
	case plainBody := <-plainDone:
		if !strings.Contains(string(plainBody), "#EXT-X-MEDIA-SEQUENCE:3\n") {
			t.Fatalf("plain GET after directive returned unexpected body:\n%s", plainBody)
		}
	case <-time.After(2 * time.Second):
		close(releaseProbe)
		t.Fatal("plain GET stalled waiting on retired unfinished probe")
	}

	close(releaseProbe)
	probeBody := <-probeDone
	if strings.Contains(string(probeBody), "#EXT-X-MEDIA-SEQUENCE:1\n") {
		t.Fatalf("retired probe regressed to seq 1:\n%s", probeBody)
	}

	// Also verify linearizability of probe writes vs directive retirement:
	// (a) an already-begun probe write completes before retirePreOpenManifestForDirective returns;
	// (b) once retired, tryBeginPreOpenProbeWrite refuses the completed entry.
	tok := "tok-completed"
	doneEntry := &preOpenCachedResponse{ready: make(chan struct{}), finished: true, body: []byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:1\n")}
	close(doneEntry.ready)
	sess.mu.Lock()
	if sess.preOpenCache == nil {
		sess.preOpenCache = make(map[string]*preOpenCachedResponse)
	}
	sess.preOpenCache[tok] = doneEntry
	sess.mu.Unlock()

	finishWrite, ok := sess.tryBeginPreOpenProbeWrite(tok, doneEntry)
	if !ok {
		t.Fatal("expected tryBeginPreOpenProbeWrite to succeed before retirement")
	}
	retireDone := make(chan struct{})
	go func() {
		sess.retirePreOpenManifestForDirective(t.Context(), tok)
		close(retireDone)
	}()
	// Wait until the token is marked retired while our write is still in progress.
	for !sess.isPreOpenManifestRetired(tok) {
		time.Sleep(time.Millisecond)
	}
	select {
	case <-retireDone:
		t.Fatal("retirePreOpenManifestForDirective returned while an in-progress probe write was still active")
	default:
	}
	finishWrite()
	select {
	case <-retireDone:
	case <-time.After(time.Second):
		t.Fatal("retirePreOpenManifestForDirective did not unblock after probe write finished")
	}
	if _, ok := sess.tryBeginPreOpenProbeWrite(tok, doneEntry); ok {
		t.Fatal("completed probe entry was still allowed to write after directive retirement")
	}

	// Stopping the session must never clear retirement or re-admit a paused probe write.
	sess.Stop()
	if _, ok := sess.tryBeginPreOpenProbeWrite(tok, doneEntry); ok {
		t.Fatal("stopped session re-admitted paused probe write after retirement")
	}
}

type benchFixedChunkBody struct {
	remaining int64
}

func (r *benchFixedChunkBody) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if int64(n) > r.remaining {
		n = int(r.remaining)
	}
	r.remaining -= int64(n)
	return n, nil
}

func (r *benchFixedChunkBody) Close() error { return nil }

type benchRoundTripFunc func(*http.Request) (*http.Response, error)

func (f benchRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type benchDeadlineResponseWriter struct {
	hdr      http.Header
	deadline time.Time
	written  int64
}

func (w *benchDeadlineResponseWriter) Header() http.Header         { return w.hdr }
func (w *benchDeadlineResponseWriter) WriteHeader(int)             {}
func (w *benchDeadlineResponseWriter) SetWriteDeadline(t time.Time) error {
	w.deadline = t
	return nil
}
func (w *benchDeadlineResponseWriter) Write(p []byte) (int, error) {
	w.written += int64(len(p))
	return len(p), nil
}

func BenchmarkRelayPump_100MB(b *testing.B) {
	const totalBytes = 100 << 20
	b.SetBytes(totalBytes)
	b.ReportAllocs()

	baseReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://origin.example/4k.ts", nil)
	if err != nil {
		b.Fatal(err)
	}
	srcBody := &benchFixedChunkBody{}
	rt := relayIdleTransport{
		base: benchRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			srcBody.remaining = totalBytes
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: totalBytes,
				Body:          srcBody,
				Request:       req,
			}, nil
		}),
		timeout: 10 * time.Second,
	}
	sink := &benchDeadlineResponseWriter{hdr: make(http.Header, 4)}
	sess := &Session{}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sink.written = 0
		resp, err := rt.RoundTrip(baseReq)
		if err != nil {
			b.Fatal(err)
		}
		cw := countingResponseWriter{ResponseWriter: sink, session: sess}
		copied, err := cw.ReadFrom(resp.Body)
		_ = resp.Body.Close()
		if err != nil || copied != totalBytes || sink.written != totalBytes {
			b.Fatalf("copied=%d written=%d err=%v", copied, sink.written, err)
		}
	}
}

type blockingCtxBody struct {
	ctx    context.Context
	chunks chan []byte
}

func (b *blockingCtxBody) Read(p []byte) (int, error) {
	select {
	case chunk, ok := <-b.chunks:
		if !ok {
			return 0, io.EOF
		}
		return copy(p, chunk), nil
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	}
}

func (b *blockingCtxBody) Close() error { return nil }

func TestRelayIdleBodyTimeoutAndDownstreamPause(t *testing.T) {
	const idleTimeout = 45 * time.Millisecond
	chunks := make(chan []byte, 4)
	rt := relayIdleTransport{
		base: benchRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       &blockingCtxBody{ctx: req.Context(), chunks: chunks},
				Request:    req,
			}, nil
		}),
		timeout: idleTimeout,
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://origin.example/live.ts", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	// Fast read #1 followed by a long pause (> 2x idleTimeout) OUTSIDE Read
	// (simulating downstream write backpressure) must NOT trigger errRelayReadIdle.
	chunks <- []byte("chunk-1")
	buf := make([]byte, 32)
	n, err := resp.Body.Read(buf)
	if err != nil || string(buf[:n]) != "chunk-1" {
		t.Fatalf("read #1 = (%q, %v), want chunk-1", buf[:n], err)
	}
	time.Sleep(2 * idleTimeout)

	chunks <- []byte("chunk-2")
	n, err = resp.Body.Read(buf)
	if err != nil || string(buf[:n]) != "chunk-2" {
		t.Fatalf("read #2 after downstream pause = (%q, %v), want chunk-2", buf[:n], err)
	}

	// Now block inside Read without upstream data: must expire with errRelayReadIdle.
	start := time.Now()
	_, err = resp.Body.Read(buf)
	elapsed := time.Since(start)
	if !errors.Is(err, errRelayReadIdle) {
		t.Fatalf("stalled read err = %v, want %v", err, errRelayReadIdle)
	}
	if elapsed < idleTimeout*8/10 || elapsed > 500*time.Millisecond {
		t.Fatalf("stalled read timed out in %v, expected near %v", elapsed, idleTimeout)
	}
}
