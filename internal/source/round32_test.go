package source

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound32SystemProxyResolverAppliesComplexBypassPerRequest(t *testing.T) {
	for _, key := range proxyEnvNames {
		t.Setenv(key, "")
	}
	const httpProxy = "http://127.0.0.1:8091"
	const httpsProxy = "http://127.0.0.1:8092"
	t.Setenv("HTTP_PROXY", httpProxy)
	t.Setenv("https_proxy", httpsProxy)
	t.Setenv("NO_PROXY", "demo-a.invalid")
	base := []string{"NO_PROXY=demo-b.invalid:80,.demo-a.invalid", "no_proxy=10.0.0.0/8"}
	resolve := systemProxyResolverFromEnv(base)
	for _, tc := range []struct{ target, want string }{
		{"http://127.0.0.1/demo-a", ""},
		{"http://[::1]/demo-a", ""},
		{"http://demo-b.invalid/demo-a", ""},
		{"http://demo-b.invalid:80/demo-a", ""},
		{"http://demo-b.invalid:8080/demo-a", httpProxy},
		{"https://demo-b.invalid/demo-a", httpsProxy},
		{"https://demo-b.invalid:80/demo-a", ""},
		{"http://demo-a.invalid/demo-b", httpProxy},
		{"http://demo-b.demo-a.invalid/demo-a", ""},
		{"http://10.0.0.10/demo-a", ""},
		{"http://192.0.2.1/demo-a", httpProxy},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.target, nil)
		if err != nil {
			t.Fatal(err)
		}
		proxy, err := resolve(req)
		if err != nil || fmtURL(proxy) != tc.want {
			t.Errorf("route for %s = %v, %v, want %q", tc.target, proxy, err, tc.want)
		}
	}
	for _, rules := range []string{"127.0.0.1,[::1],::1", "demo-a.invalid"} {
		t.Setenv("https_proxy", httpProxy)
		if mediaNeedsDynamicProxy(rules, "http://demo-a.invalid") {
			t.Errorf("simple bypass %q enabled the bridge", rules)
		}
	}
}

func TestRound32FFprobeFollowsPortScopedSystemProxyRules(t *testing.T) {
	ffprobe := round32FFprobe(t)
	media := round32MediaPNG(t)
	var directHits, originHits, proxyHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/demo-b.png" {
			directHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(media)
			return
		}
		originHits.Add(1)
		http.Redirect(w, r, r.URL.Query().Get("demo-a"), http.StatusFound)
	}))
	defer origin.Close()
	_, port, _ := net.SplitHostPort(origin.Listener.Addr().String())
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if r.URL.Host != "demo-b.invalid:8080" || r.URL.Path != "/demo-b.png" {
			t.Errorf("unexpected upstream proxy target %s", r.URL)
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(media)
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "127.0.0.1,demo-b.invalid:80")
	for _, tc := range []struct {
		name, redirect                string
		wantDirectHits, wantProxyHits bool
		unresolvable                  bool
	}{
		{"exempt port", "http://demo-b.invalid:80/demo-b.png", false, false, true},
		{"exempt origin", "http://localhost.:" + port + "/demo-b.png", true, false, false},
		{"non-exempt port", "http://demo-b.invalid:8080/demo-b.png", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originHits.Store(0)
			directHits.Store(0)
			proxyHits.Store(0)
			target := origin.URL + "/demo-a?demo-a=" + tc.redirect
			base := append(os.Environ(), "no_proxy=localhost.:"+port)
			env, cleanup, err := MediaSubprocessProxyEnv(base, target, "", true, false, false)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			addr := assertRound32BridgeEnv(t, env)
			out, err := runRound32FFprobe(t, ffprobe, target, env)
			// The reserved .invalid host has no direct DNS record. Successful
			// direct playback is exercised separately with the loopback origin.
			if tc.unresolvable && err == nil || !tc.unresolvable && (err != nil || strings.TrimSpace(out) != "png") {
				t.Errorf("ffprobe output=%q, error=%v", out, err)
			}
			if originHits.Load() == 0 || (directHits.Load() > 0) != tc.wantDirectHits || (proxyHits.Load() > 0) != tc.wantProxyHits {
				t.Errorf("redirect hits=%d, direct media hits=%d, proxy hits=%d", originHits.Load(), directHits.Load(), proxyHits.Load())
			}
			cleanup()
			if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
				_ = conn.Close()
				t.Error("proxy bridge still listening after cleanup")
			}
		})
	}
}

func TestRound32FFprobeSwitchesProxiesOnHTTPSRedirect(t *testing.T) {
	ffprobe := round32FFprobe(t)
	media := round32MediaPNG(t)
	var httpHits, httpsHits, originHits atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(media)
	}))
	defer origin.Close()
	httpProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		if r.Method != http.MethodGet || r.URL.Hostname() != "demo-a.invalid" || r.URL.Path != "/demo-a" {
			t.Errorf("unexpected HTTP proxy request: %s %s", r.Method, r.URL)
		}
		http.Redirect(w, r, "https://demo-b.invalid/demo-b.png", http.StatusFound)
	}))
	defer httpProxy.Close()
	httpsProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpsHits.Add(1)
		if r.Method != http.MethodConnect || r.Host != "demo-b.invalid:443" {
			t.Errorf("unexpected HTTPS proxy request: %s %s", r.Method, r.Host)
			http.Error(w, "demo-b", http.StatusBadGateway)
			return
		}
		server, err := net.DialTimeout("tcp", origin.Listener.Addr().String(), time.Second)
		if err != nil {
			t.Error(err)
			http.Error(w, "demo-b", http.StatusBadGateway)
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
	defer httpsProxy.Close()
	t.Setenv("HTTP_PROXY", httpProxy.URL)
	t.Setenv("HTTPS_PROXY", httpsProxy.URL)
	const target = "http://demo-a.invalid/demo-a"
	env, cleanup, err := MediaSubprocessProxyEnv(os.Environ(), target, "", true, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	assertRound32BridgeEnv(t, env)
	out, err := runRound32FFprobe(t, ffprobe, target, env, "-tls_verify", "0")
	if err != nil || strings.TrimSpace(out) != "png" || httpHits.Load() == 0 || httpsHits.Load() == 0 || originHits.Load() == 0 {
		t.Fatalf("ffprobe output=%q, error=%v, HTTP proxy=%d, HTTPS proxy=%d, origin=%d", out, err,
			httpHits.Load(), httpsHits.Load(), originHits.Load())
	}
}

func round32FFprobe(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	for _, key := range proxyEnvNames {
		t.Setenv(key, "")
	}
	return path
}

func runRound32FFprobe(t *testing.T, ffprobe, target string, env []string, inputOptions ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	args := []string{"-v", "error", "-show_entries", "stream=codec_name", "-of", "default=noprint_wrappers=1:nokey=1"}
	args = append(args, inputOptions...)
	cmd := exec.CommandContext(ctx, ffprobe, append(args, target)...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func round32MediaPNG(t *testing.T) []byte {
	t.Helper()
	var media bytes.Buffer
	if err := png.Encode(&media, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return media.Bytes()
}

func assertRound32BridgeEnv(t *testing.T, env []string) string {
	t.Helper()
	for _, entry := range env {
		proxy, ok := strings.CutPrefix(entry, "http_proxy=http://127.0.0.1:")
		if !ok || proxy == "" {
			continue
		}
		for _, want := range []string{"NO_PROXY=" + mediaLoopbackBypass, "no_proxy=" + mediaLoopbackBypass,
			"https_proxy=http://127.0.0.1:" + proxy, "HTTPS_PROXY=http://127.0.0.1:" + proxy, "HTTP_PROXY=http://127.0.0.1:" + proxy} {
			if !slices.Contains(env, want) {
				t.Errorf("expected subprocess setting %q", want)
			}
		}
		return "127.0.0.1:" + proxy
	}
	t.Fatal("subprocess environment missing the loopback proxy bridge")
	return ""
}
