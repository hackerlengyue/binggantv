package player

import (
	"bytes"
	"context"
	"errors"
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
