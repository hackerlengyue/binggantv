package source

import (
	"bytes"
	"context"
	"image"
	"image/png"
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

func TestRound31SystemProxySurvivesCompatibleBypass(t *testing.T) {
	const httpProxy = "http://127.0.0.1:8091"
	const httpsProxy = "http://127.0.0.1:8092"
	for _, tc := range []struct {
		name, target, noProxy, httpProxy, httpsProxy, want string
		bridge                                             bool
	}{
		{"loopback IPv4", "http://127.0.0.1/demo-a", "", httpProxy, httpsProxy, "", true},
		{"localhost", "http://localhost/demo-a", "", httpProxy, httpProxy, httpProxy, false},
		{"loopback IPv6", "http://[::1]/demo-a", "", httpProxy, httpProxy, httpProxy, false},
		{"case-insensitive host", "http://demo-a/demo-a", "DEMO-A", httpProxy, httpProxy, httpProxy, false},
		{"suffix", "http://demo-a.demo-b/demo-a", ".demo-b", httpProxy, httpProxy, "", true},
		{"bare suffix", "http://demo-a.demo-b/demo-a", "demo-b", httpProxy, httpProxy, httpProxy, false},
		{"HTTPS preference", "https://demo-a/demo-b", "demo-a", httpProxy, httpsProxy, "", true},
		{"HTTP-only proxy", "https://demo-a/demo-b", "", httpProxy, "", "", true},
		{"HTTPS-only proxy", "http://demo-a/demo-b", "", "", httpsProxy, "", true},
		{"port-only bypass", "http://demo-a:80/demo-b", "demo-a:80", httpProxy, httpProxy, "", true},
		{"CIDR-only bypass", "http://192.0.2.1/demo-b", "192.0.2.0/24", httpProxy, httpProxy, "", true},
		{"wildcard bypass", "http://demo-a/demo-b", "*", httpProxy, httpProxy, "", false},
		{"unknown subdomain suffix", "http://demo-a/demo-b", "mo-a", httpProxy, httpProxy, httpProxy, false},
		{"no ambient proxy", "http://demo-a/demo-b", "demo-a:80", "", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, key := range proxyEnvNames {
				t.Setenv(key, "")
			}
			t.Setenv("HTTP_PROXY", tc.httpProxy)
			t.Setenv("HTTPS_PROXY", tc.httpsProxy)
			t.Setenv("NO_PROXY", tc.noProxy)
			env, cleanup, err := MediaSubprocessProxyEnv(os.Environ(), tc.target, "", true, false, false)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			if tc.bridge {
				assertRound32BridgeEnv(t, env)
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.target, nil)
				if err != nil {
					t.Fatal(err)
				}
				proxy, err := systemProxyResolverFromEnv(os.Environ())(req)
				if err != nil || fmtURL(proxy) != tc.want {
					t.Errorf("route for %s = %v, %v, want %q", tc.target, proxy, err, tc.want)
				}
				return
			}
			if tc.want == "" {
				for _, name := range proxyEnvNames {
					if slices.ContainsFunc(env, func(entry string) bool { return strings.HasPrefix(entry, name+"=") }) {
						t.Errorf("direct subprocess retained %s", name)
					}
				}
				return
			}
			for _, entry := range []string{"http_proxy=" + tc.want, "https_proxy=" + tc.want} {
				if !slices.Contains(env, entry) {
					t.Errorf("subprocess environment missing %q", entry)
				}
			}
			foundNoProxy := false
			for _, entry := range env {
				if rules, ok := strings.CutPrefix(entry, "no_proxy="); ok {
					foundNoProxy = true
					if !strings.Contains(rules, "127.0.0.1") || (tc.noProxy != "" && !strings.Contains(rules, tc.noProxy)) {
						t.Errorf("unexpected subprocess no_proxy %q", rules)
					}
					if tc.name == "case-insensitive host" && !matchesFFmpegHostPattern("demo-a", rules) {
						t.Errorf("FFmpeg cannot match mixed-case bypass %q", rules)
					}
				}
			}
			if !foundNoProxy {
				t.Error("subprocess environment missing no_proxy")
			}
		})
	}
}

func TestRound31FFprobeFollowsLoopbackRedirectThroughSystemProxy(t *testing.T) {
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	var media bytes.Buffer
	if err := png.Encode(&media, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	const remote = "http://demo-b.invalid/demo-b.png"
	var originHits, proxyHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		http.Redirect(w, r, remote, http.StatusFound)
	}))
	defer origin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Hostname() != "demo-b.invalid" || r.URL.Path != "/demo-b.png" {
			t.Errorf("proxy received unexpected target %s", r.URL)
			http.Error(w, "demo-a", http.StatusBadGateway)
			return
		}
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(media.Bytes())
	}))
	defer proxy.Close()
	for _, key := range proxyEnvNames {
		t.Setenv(key, "")
	}
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "127.0.0.1")
	target := origin.URL + "/demo-a"
	env, cleanup, err := MediaSubprocessProxyEnv(os.Environ(), target, "", true, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffprobe, "-v", "error", "-show_entries", "stream=codec_name",
		"-of", "default=noprint_wrappers=1:nokey=1", target)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "png" || originHits.Load() == 0 || proxyHits.Load() == 0 {
		t.Fatalf("ffprobe output=%q, error=%v, direct hits=%d, proxy hits=%d", out, err, originHits.Load(), proxyHits.Load())
	}
}
