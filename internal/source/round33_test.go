package source

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound33FFprobeUsesHTTPSOnlyProxyAfterRedirect(t *testing.T) {
	ffprobe := round32FFprobe(t)
	media := round32MediaPNG(t)
	var directHits, connectHits, mediaHits atomic.Int32
	tlsOrigin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/demo-b.png" {
			t.Errorf("unexpected media path %q", r.URL.Path)
		}
		mediaHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(media)
	}))
	defer tlsOrigin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "demo-b.invalid:443" {
			t.Errorf("HTTPS_PROXY received %s %s", r.Method, r.Host)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		connectHits.Add(1)
		server, err := net.DialTimeout("tcp", tlsOrigin.Listener.Addr().String(), time.Second)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer server.Close()
		client, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer client.Close()
		_ = client.SetDeadline(time.Now().Add(4 * time.Second))
		_ = server.SetDeadline(time.Now().Add(4 * time.Second))
		_, _ = io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
		copied := make(chan struct{})
		go func() {
			defer close(copied)
			_, _ = io.Copy(server, rw.Reader)
			_ = server.(*net.TCPConn).CloseWrite()
		}()
		_, _ = io.Copy(client, server)
		_ = client.Close()
		<-copied
	}))
	defer proxy.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		http.Redirect(w, r, r.URL.Query().Get("demo-a")+"://demo-b.invalid/demo-b.png", http.StatusFound)
	}))
	defer redirector.Close()
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "127.0.0.1")
	for _, scheme := range []string{"https", "http"} {
		t.Run(scheme, func(t *testing.T) {
			target := redirector.URL + "/demo-a?demo-a=" + scheme
			env, cleanup, err := MediaSubprocessProxyEnv(os.Environ(), target, "", true, false, false)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			addr := assertRound32BridgeEnv(t, env)
			if "http://"+addr == proxy.URL {
				t.Error("subprocess received the upstream proxy instead of the bridge")
			}
			beforeDirect, beforeConnect, beforeMedia := directHits.Load(), connectHits.Load(), mediaHits.Load()
			out, err := runRound32FFprobe(t, ffprobe, target, env, "-tls_verify", "0")
			if scheme == "https" {
				if err != nil || strings.TrimSpace(out) != "png" || connectHits.Load() <= beforeConnect || mediaHits.Load() <= beforeMedia {
					t.Errorf("FFprobe=%q, error=%v, CONNECTs=%d, media requests=%d", out, err, connectHits.Load()-beforeConnect, mediaHits.Load()-beforeMedia)
				}
			} else if err == nil || connectHits.Load() != beforeConnect || mediaHits.Load() != beforeMedia {
				t.Errorf("unresolvable HTTP redirect returned %q, error=%v, CONNECTs=%d, media requests=%d", out, err, connectHits.Load()-beforeConnect, mediaHits.Load()-beforeMedia)
			}
			if directHits.Load() <= beforeDirect {
				t.Error("FFprobe did not reach the local redirector")
			}
			cleanup()
			if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
				_ = conn.Close()
				t.Error("proxy bridge still listening after cleanup")
			}
		})
	}
}

func TestRound33MediaBridgeUsesDifferentNativeProxies(t *testing.T) {
	for _, key := range proxyEnvNames {
		t.Setenv(key, "")
	}
	previous := nativeSystemProxy
	t.Cleanup(func() { nativeSystemProxy = previous })
	const target = "https://demo-b.invalid/demo-b.png"
	const proxyURL = "http://127.0.0.1:8092"
	nativeSystemProxy = func(r *http.Request) (*url.URL, error) {
		if r.URL.Scheme == "https" {
			return url.Parse(proxyURL)
		}
		return nil, nil
	}
	env, cleanup, err := MediaSubprocessProxyEnv(nil, target, "", true, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if addr := assertRound32BridgeEnv(t, env); "http://"+addr == proxyURL {
		t.Fatal("subprocess received the native upstream proxy instead of the bridge")
	}
	resolve := systemProxyResolverFromEnv(nil)
	for _, target := range []string{target, "http://demo-a.invalid/demo-a"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := resolve(req)
		if want := EffectiveSystemProxyForURL(target); err != nil || fmtURL(got) != want {
			t.Errorf("route for %s = %v, %v, want %q", target, got, err, want)
		}
	}
}

func TestRound33FFprobeDecodesPNGAfterEarlyHints(t *testing.T) {
	ffprobe := round32FFprobe(t)
	media := round32MediaPNG(t)
	var hits atomic.Int32
	const target = "http://demo-b.invalid/demo-b.png"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Hostname() != "demo-b.invalid" || r.URL.Path != "/demo-b.png" {
			t.Errorf("unexpected upstream request %s", r.RequestURI)
		}
		hits.Add(1)
		w.Header().Set("Link", "</demo-a>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Link")
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(media)
	}))
	defer upstream.Close()
	t.Setenv("HTTP_PROXY", upstream.URL)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:8092")
	env, cleanup, err := MediaSubprocessProxyEnv(os.Environ(), target, "", true, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	assertRound32BridgeEnv(t, env)
	out, err := runRound32FFprobe(t, ffprobe, target, env, "-count_frames", "-show_entries", "stream=codec_name,nb_read_frames")
	if err != nil || strings.TrimSpace(out) != "png\n1" || hits.Load() == 0 {
		t.Fatalf("FFprobe output=%q, error=%v, upstream requests=%d", out, err, hits.Load())
	}
}
