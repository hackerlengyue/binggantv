package source

import (
	"bytes"
	"context"
	"image"
	"image/png"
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

func TestRound30SystemProxyMergesBypassRules(t *testing.T) {
	for _, name := range proxyEnvNames {
		t.Setenv(name, "")
	}
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:8091")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:8091")
	t.Setenv("NO_PROXY", "demo-a")
	for _, tc := range []struct {
		name string
		env  []string
		want string
	}{
		{"both cases", []string{"NO_PROXY=demo-b, 127.0.0.1", "no_proxy=demo-a,demo-b,localhost"}, "demo-b,127.0.0.1,demo-a,localhost,::1"},
		{"fallback to parent", []string{"no_proxy=demo-b"}, "demo-a,demo-b,127.0.0.1,localhost,::1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, cleanup, err := MediaSubprocessProxyEnv(tc.env, "http://demo-b.test/demo-a", "", true, false, false)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			for _, want := range []string{"no_proxy=" + tc.want, "NO_PROXY=" + tc.want, "http_proxy=http://127.0.0.1:8091"} {
				if !slices.Contains(env, want) {
					t.Errorf("environment %v missing %q", env, want)
				}
			}
		})
	}
}

func TestRound30FFprobeBypassesSystemProxyOnLoopbackRedirect(t *testing.T) {
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	var media bytes.Buffer
	if err := png.Encode(&media, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	var mediaHits, proxyHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mediaHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(media.Bytes())
	}))
	defer origin.Close()
	const target = "http://demo-a/demo-a"
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Hostname() != "demo-a" || r.URL.Path != "/demo-a" {
			t.Errorf("redirect was sent to proxy: %s", r.URL)
			http.Error(w, "unexpected proxy request", http.StatusBadGateway)
			return
		}
		proxyHits.Add(1)
		http.Redirect(w, r, origin.URL+"/demo-b.png", http.StatusFound)
	}))
	defer proxy.Close()
	for _, name := range proxyEnvNames {
		t.Setenv(name, "")
	}
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "127.0.0.1")
	env, cleanup, err := MediaSubprocessProxyEnv(os.Environ(), target, "", true, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	addr := assertRound32BridgeEnv(t, env)
	if "http://"+addr == proxy.URL {
		t.Fatal("subprocess received the upstream proxy instead of the bridge")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffprobe, "-v", "error", "-show_entries", "stream=codec_name",
		"-of", "default=noprint_wrappers=1:nokey=1", target)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "png" || proxyHits.Load() == 0 || mediaHits.Load() == 0 {
		t.Fatalf("ffprobe output=%q error=%v, proxy hits=%d, origin hits=%d", out, err, proxyHits.Load(), mediaHits.Load())
	}
	cleanup()
	if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		_ = conn.Close()
		t.Error("proxy bridge still listening after cleanup")
	}
}
