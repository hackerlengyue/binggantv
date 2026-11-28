package player

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound14RefererOnlyRedirectAndCrossOriginSegmentIsolation(t *testing.T) {
	var mu sync.Mutex
	var targetReferers []string
	targetB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		targetReferers = append(targetReferers, r.Header.Get("Referer"))
		mu.Unlock()
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write([]byte("seg-b"))
	}))
	defer targetB.Close()

	originA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redir.ts":
			http.Redirect(w, r, targetB.URL+"/media.ts", http.StatusFound)
		case "/live.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:2.0,\n"+targetB.URL+"/seg.ts\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer originA.Close()

	// 1. FFprobe with Referer-only header (no Authorization/Cookie) MUST NOT leak Referer across redirect.
	if FindFFprobe("") != "" {
		_, _ = ProbeStreamInfoWithProxy(
			context.Background(),
			"",
			originA.URL+"/redir.ts",
			"TestUA",
			map[string]string{"Referer": "https://secret-portal.example/token=xyz"},
			"",
			false,
		)
		mu.Lock()
		if len(targetReferers) == 0 {
			mu.Unlock()
			t.Fatal("expected FFprobe redirect to reach targetB")
		}
		for i, ref := range targetReferers {
			if ref != "" {
				mu.Unlock()
				t.Fatalf("FFprobe Referer-only redirect [req %d] leaked Referer=%q", i, ref)
			}
		}
		targetReferers = nil
		mu.Unlock()
	}

	// 2. HLS relay MUST strip Referer on cross-origin segment requests.
	srv := NewRelayServer(false)
	defer srv.Close()
	sess, err := srv.StartHTTPProxySession(context.Background(), StreamOptions{
		URL:          originA.URL + "/live.m3u8",
		Referer:      "https://secret-portal.example/ref",
		HLSPreselect: false,
		HTTPClient:   originA.Client(),
	})
	if err != nil {
		t.Fatalf("StartHTTPProxySession: %v", err)
	}
	defer sess.Stop()

	resp, err := http.Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("GET playlist: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	base := sess.LocalURL[:strings.Index(sess.LocalURL, "/proxy/")]
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "/proxy/") {
			r2, err := http.Get(base + line)
			if err != nil {
				t.Fatalf("GET cross-origin seg: %v", err)
			}
			_, _ = io.ReadAll(r2.Body)
			_ = r2.Body.Close()
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(targetReferers) == 0 {
		t.Fatal("expected cross-origin HLS segment to reach targetB")
	}
	for i, ref := range targetReferers {
		if ref != "" {
			t.Fatalf("HLS relay cross-origin segment [req %d] leaked Referer=%q", i, ref)
		}
	}
}

func TestRound14ExplicitProxyIgnoresNoProxyAndRejectsNonHTTP(t *testing.T) {
	var directHits, proxyHits atomic.Int32
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer directSrv.Close()

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxySrv.Close()

	// 1. Even with no_proxy=127.0.0.1 set in ambient env, explicit HTTP proxy MUST be used by ffprobe.
	if FindFFprobe("") != "" {
		t.Setenv("no_proxy", "127.0.0.1,localhost")
		t.Setenv("NO_PROXY", "127.0.0.1,localhost")
		_, _ = ProbeStreamInfoWithProxy(context.Background(), "", directSrv.URL+"/live.ts", "UA", nil, proxySrv.URL, false)
		if directHits.Load() != 0 {
			t.Fatalf("explicit proxy bypassed due to no_proxy=127.0.0.1 (directHits=%d proxyHits=%d)", directHits.Load(), proxyHits.Load())
		}
		if proxyHits.Load() == 0 {
			t.Fatalf("expected explicit proxy to receive ffprobe request (proxyHits=%d)", proxyHits.Load())
		}
	}

	// 2. Non-HTTP (RTSP) with malformed OR valid explicit proxy MUST fail closed.
	if FindFFprobe("") != "" {
		if _, err := ProbeStreamInfoWithProxy(context.Background(), "", "rtsp://127.0.0.1:554/live", "UA", nil, "://bad-proxy", false); err == nil {
			t.Fatal("expected RTSP ProbeStreamInfoWithProxy to reject malformed proxy")
		}
		if _, err := ProbeStreamInfoWithProxy(context.Background(), "", "rtsp://127.0.0.1:554/live", "UA", nil, proxySrv.URL, false); err == nil {
			t.Fatal("expected RTSP ProbeStreamInfoWithProxy to fail closed when proxy configured")
		}
	}
	if _, err := exec.LookPath("ffmpeg"); err == nil {
		srv := NewRelayServer(false)
		defer srv.Close()
		if _, err := srv.StartSession(context.Background(), StreamOptions{
			URL:          "rtsp://127.0.0.1:554/live",
			ProxyURL:     proxySrv.URL,
			RTSPRedirect: true,
			Timeout:      2 * time.Second,
		}); err == nil {
			t.Fatal("expected StartSession for RTSP with proxy to fail closed")
		}
	}
}

func TestRound14HLSCookiesRedirectAndPathScope(t *testing.T) {
	var publicCookie atomic.Value
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.SetCookie(w, &http.Cookie{Name: "tok", Value: "p-secret", Path: "/private"})
			http.Redirect(w, r, "/private/live.m3u8", http.StatusFound)
		case "/private/live.m3u8":
			ck, err := r.Cookie("tok")
			if err != nil || ck.Value != "p-secret" {
				http.Error(w, "forbidden playlist", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:2.0,\n/private/seg.ts\n#EXTINF:2.0,\n/public/seg.ts\n")
		case "/private/seg.ts":
			ck, err := r.Cookie("tok")
			if err != nil || ck.Value != "p-secret" {
				http.Error(w, "forbidden private seg", http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte("PRIVATE-OK"))
		case "/public/seg.ts":
			publicCookie.Store(r.Header.Get("Cookie"))
			_, _ = w.Write([]byte("PUBLIC-OK"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	srv := NewRelayServer(false)
	defer srv.Close()
	sess, err := srv.StartHTTPProxySession(context.Background(), StreamOptions{
		URL:          up.URL + "/start",
		HLSPreselect: false,
		HTTPClient:   up.Client(),
	})
	if err != nil {
		t.Fatalf("StartHTTPProxySession: %v", err)
	}
	defer sess.Stop()

	// 1. Playlist behind same-origin 302 Set-Cookie MUST succeed (200 OK, not 403).
	resp, err := http.Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("GET /start: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK after 302 Set-Cookie redirect, got %d (%s)", resp.StatusCode, string(raw))
	}

	var segPaths []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "/proxy/") {
			segPaths = append(segPaths, line)
		}
	}
	if len(segPaths) != 2 {
		t.Fatalf("expected 2 rewritten segments, got %d:\n%s", len(segPaths), string(raw))
	}
	base := sess.LocalURL[:strings.Index(sess.LocalURL, "/proxy/")]

	// 2. /private/seg.ts receives Path=/private cookie -> 200 OK.
	rPriv, err := http.Get(base + segPaths[0])
	if err != nil {
		t.Fatalf("GET /private/seg.ts: %v", err)
	}
	bodyPriv, _ := io.ReadAll(rPriv.Body)
	_ = rPriv.Body.Close()
	if rPriv.StatusCode != http.StatusOK || string(bodyPriv) != "PRIVATE-OK" {
		t.Fatalf("private segment failed: status=%d body=%q", rPriv.StatusCode, string(bodyPriv))
	}

	// 3. /public/seg.ts MUST NOT receive Path=/private cookie!
	rPub, err := http.Get(base + segPaths[1])
	if err != nil {
		t.Fatalf("GET /public/seg.ts: %v", err)
	}
	_, _ = io.ReadAll(rPub.Body)
	_ = rPub.Body.Close()
	if got, _ := publicCookie.Load().(string); got != "" {
		t.Fatalf("Path=/private cookie leaked onto /public/seg.ts: Cookie=%q", got)
	}
}

func TestRound14HTTPRelayHonorsStartupResponseHeaderTimeout(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer stalled.Close()

	srv := NewRelayServer(false)
	defer srv.Close()
	sess, err := srv.StartHTTPProxySession(context.Background(), StreamOptions{
		URL:          stalled.URL + "/live.m3u8",
		HLSPreselect: false,
		Timeout:      40 * time.Millisecond,
		HTTPClient:   stalled.Client(),
	})
	if err != nil {
		t.Fatalf("StartHTTPProxySession: %v", err)
	}
	defer sess.Stop()

	start := time.Now()
	resp, err := http.Get(sess.LocalURL)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("GET relay: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 Bad Gateway on startup timeout, got %d", resp.StatusCode)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("relay ignored 40ms startup timeout (elapsed=%v)", elapsed)
	}
}

func TestRound14FFmpegArgsHonorSecondOpenMiniBufferAndMulticastFCC(t *testing.T) {
	baseOpts := StreamOptions{
		URL:               "udp://239.0.0.1:5000",
		SecondOpen:        false,
		MiniBufferTimeSec: 2,
		OptimizeMulticast: false,
	}
	argsBase := BuildFFmpegHLSArgs(baseOpts, baseOpts.URL, "seg_%05d.ts", "index.m3u8", false)

	tunedOpts := StreamOptions{
		URL:               "udp://239.0.0.1:5000",
		SecondOpen:        true,
		MiniBufferTimeSec: 12,
		OptimizeMulticast: true,
	}
	argsTuned := BuildFFmpegHLSArgs(tunedOpts, tunedOpts.URL, "seg_%05d.ts", "index.m3u8", false)

	if slices.Contains(argsBase, "-probesize") {
		t.Fatalf("SecondOpen=false should not set -probesize: %v", argsBase)
	}
	if !slices.Contains(argsTuned, "-probesize") || !slices.Contains(argsTuned, "-hls_init_time") {
		t.Fatalf("SecondOpen=true missing fast startup flags: %v", argsTuned)
	}
	if !slices.Contains(argsTuned, "low_delay") || !strings.Contains(strings.Join(argsTuned, " "), "fifo_size=5000000") {
		t.Fatalf("OptimizeMulticast=true missing FCC/FIFO flags: %v", argsTuned)
	}
	if strings.Contains(strings.Join(argsBase, " "), "fifo_size=") {
		t.Fatalf("OptimizeMulticast=false should not inject multicast fifo params: %v", argsBase)
	}
	idxBase := slices.Index(argsBase, "-hls_list_size")
	idxTuned := slices.Index(argsTuned, "-hls_list_size")
	if idxBase < 0 || idxTuned < 0 || argsBase[idxBase+1] == argsTuned[idxTuned+1] {
		t.Fatalf("MiniBufferTimeSec did not change -hls_list_size: base=%v tuned=%v", argsBase, argsTuned)
	}
}
