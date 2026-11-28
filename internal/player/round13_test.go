package player

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound13RelayCrossOriginRedirectStripsReferer(t *testing.T) {
	var mu sync.Mutex
	var gotReferer string
	targetB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotReferer = r.Header.Get("Referer")
		mu.Unlock()
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write([]byte("ok"))
	}))
	defer targetB.Close()

	originA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetB.URL+"/media.ts", http.StatusFound)
	}))
	defer originA.Close()

	srv := NewRelayServer(false)
	defer srv.Close()

	sess, err := srv.StartHTTPProxySession(context.Background(), StreamOptions{
		URL:          originA.URL + "/live/xtuser/xtsecret/100.ts",
		HLSPreselect: false,
		HTTPClient:   originA.Client(),
	})
	if err != nil {
		t.Fatalf("StartHTTPProxySession: %v", err)
	}
	defer sess.Stop()

	resp, err := http.Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("GET local relay: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if gotReferer != "" {
		t.Fatalf("relay cross-origin redirect leaked Referer=%q", gotReferer)
	}
}

func TestRound13RelayAndProbeFailClosedOnInvalidProxyWithoutCredentials(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()

	for _, badProxy := range []string{"://bad-proxy", "socks5://127.0.0.1", "ftp://127.0.0.1:21"} {
		t.Run("probe_"+badProxy, func(t *testing.T) {
			if FindFFprobe("") == "" {
				t.Skip("ffprobe unavailable")
			}
			_, err := ProbeStreamInfoWithProxy(context.Background(), "", up.URL+"/live.ts", "UA", nil, badProxy, false)
			if err == nil {
				t.Fatalf("ProbeStreamInfoWithProxy accepted invalid proxy %q", badProxy)
			}
		})
		t.Run("ffmpeg_hls_"+badProxy, func(t *testing.T) {
			if _, err := exec.LookPath("ffmpeg"); err != nil {
				t.Skip("ffmpeg unavailable")
			}
			srv := NewRelayServer(false)
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := srv.StartSession(ctx, StreamOptions{
				URL:           up.URL + "/live.ts",
				ProxyURL:      badProxy,
				ForceTransmux: true,
				Timeout:       3 * time.Second,
			})
			if err == nil {
				t.Fatalf("StartSession(ForceTransmux) accepted invalid proxy %q", badProxy)
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 upstream hits on invalid proxy, got %d", hits.Load())
	}
}

func TestRound13HLSRelayPreservesSessionCookiesWithPreselectOff(t *testing.T) {
	var foreignCookie atomic.Value
	foreignSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignCookie.Store(r.Header.Get("Cookie"))
		_, _ = w.Write([]byte("foreign-seg"))
	}))
	defer foreignSrv.Close()

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live.m3u8":
			http.SetCookie(w, &http.Cookie{Name: "playtok", Value: "sess-xyz", Path: "/"})
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:2.0,\nseg0.ts\n#EXTINF:2.0,\n"+foreignSrv.URL+"/other.ts\n")
		case "/seg0.ts":
			ck, err := r.Cookie("playtok")
			if err != nil || ck.Value != "sess-xyz" {
				http.Error(w, "missing playback cookie", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write([]byte("SEGMENT-OK"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	srv := NewRelayServer(false)
	defer srv.Close()

	sess, err := srv.StartHTTPProxySession(context.Background(), StreamOptions{
		URL:          up.URL + "/live.m3u8",
		HLSPreselect: false,
		HTTPClient:   up.Client(),
	})
	if err != nil {
		t.Fatalf("StartHTTPProxySession: %v", err)
	}
	defer sess.Stop()

	// 1. Fetch playlist via relay (sets playtok cookie).
	resp, err := http.Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("GET playlist: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	var segPaths []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "/proxy/") {
			segPaths = append(segPaths, line)
		}
	}
	if len(segPaths) != 2 {
		t.Fatalf("expected 2 rewritten segment paths, got %d:\n%s", len(segPaths), string(raw))
	}

	// Base "http://127.0.0.1:PORT" from sess.LocalURL.
	base := sess.LocalURL[:strings.Index(sess.LocalURL, "/proxy/")]

	// 2. Same-origin segment MUST receive playtok cookie and return 200 OK.
	segResp, err := http.Get(base + segPaths[0])
	if err != nil {
		t.Fatalf("GET same-origin seg: %v", err)
	}
	segBody, _ := io.ReadAll(segResp.Body)
	_ = segResp.Body.Close()
	if segResp.StatusCode != http.StatusOK || string(segBody) != "SEGMENT-OK" {
		t.Fatalf("same-origin segment failed with status=%d body=%q", segResp.StatusCode, string(segBody))
	}

	// 3. Cross-origin segment MUST NOT receive playtok cookie.
	forResp, err := http.Get(base + segPaths[1])
	if err != nil {
		t.Fatalf("GET cross-origin seg: %v", err)
	}
	_, _ = io.ReadAll(forResp.Body)
	_ = forResp.Body.Close()
	if got, _ := foreignCookie.Load().(string); got != "" {
		t.Fatalf("cross-origin segment leaked session cookie %q", got)
	}
}
