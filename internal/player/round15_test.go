package player

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/model"
)

func TestRound15CatchupRejectsLocalPaths(t *testing.T) {
	now := time.Now()
	for _, tpl := range []string{
		"/etc/passwd",
		"file:///tmp/secret.ts",
		"concat:/etc/passwd",
		"relative/path.m3u8",
	} {
		ch := model.Channel{
			model.KeyName:          "Test",
			model.KeyURL:           "http://example.com/live.m3u8",
			model.KeyCatchup:       "default",
			model.KeyCatchupSource: tpl,
		}
		if got, ok := BuildCatchupURL(ch, "", "", now.Add(-time.Hour), now, false); ok || got != "" {
			t.Fatalf("expected BuildCatchupURL to reject %q, got %q (ok=%v)", tpl, got, ok)
		}
	}
}

func TestRound15RelayRejectsLocalFilesWithoutAllowFlag(t *testing.T) {
	srv := NewRelayServer(false)
	defer srv.Close()

	for _, localTarget := range []string{"/etc/passwd", "file:///etc/passwd"} {
		if _, err := srv.StartSession(context.Background(), StreamOptions{
			URL:           localTarget,
			ForceTransmux: true,
		}); err == nil {
			t.Fatalf("expected StartSession to reject local path %q when AllowLocalFile=false", localTarget)
		}
	}
}

func TestRound15RelayRejectsUnregisteredTargetTokens(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "OK")
	}))
	defer up.Close()

	srv := NewRelayServer(false)
	defer srv.Close()

	sess, err := srv.StartHTTPProxySession(context.Background(), StreamOptions{
		URL:        up.URL + "/allowed.ts",
		HTTPClient: up.Client(),
	})
	if err != nil {
		t.Fatalf("StartHTTPProxySession: %v", err)
	}
	defer sess.Stop()

	forged := "http://" + srv.baseAddr + "/proxy/" + sess.ID + "/seg.ts?t=deadbeefdeadbeefdeadbeefdeadbeef"
	resp, err := http.Get(forged)
	if err != nil {
		t.Fatalf("GET forged token: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for forged token, got %d", resp.StatusCode)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 upstream hits for forged token, got %d", hits.Load())
	}
}

func TestRound15HLSPreselectDoesNotWidenCookiePathOrBypassBounce(t *testing.T) {
	t.Run("default path cookie does not leak to sibling directory variant", func(t *testing.T) {
		var otherDirCookie atomic.Value
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/auth/master.m3u8":
				// Cookie without explicit Path defaults to /auth per RFC 6265 §5.1.4.
				http.SetCookie(w, &http.Cookie{Name: "auth_only", Value: "secret"})
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=3000000,RESOLUTION=1920x1080\n/other/high.m3u8\n")
			case "/other/high.m3u8":
				otherDirCookie.Store(r.Header.Get("Cookie"))
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:1,\n/other/seg0.ts\n")
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		relay := NewRelayServer(false)
		defer relay.Close()
		sess, err := relay.StartSession(context.Background(), StreamOptions{
			URL:          srv.URL + "/auth/master.m3u8",
			HLSPreselect: true,
			PreferredDPI: DPIHigh,
			HTTPClient:   srv.Client(),
		})
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		defer sess.Stop()

		resp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatalf("GET variant via relay: %v", err)
		}
		_ = resp.Body.Close()
		if got, _ := otherDirCookie.Load().(string); strings.Contains(got, "auth_only") {
			t.Fatalf("cookie scoped to /auth leaked to sibling directory /other/high.m3u8: %q", got)
		}
	})

	t.Run("bounce A->B->A does not store or replay cookies from bounce", func(t *testing.T) {
		var bouncedVariantCookie atomic.Value
		var srvA, srvB *httptest.Server
		srvA = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/master.m3u8":
				http.Redirect(w, r, srvB.URL+"/bounce", http.StatusFound)
			case "/bounced-master.m3u8":
				http.SetCookie(w, &http.Cookie{Name: "poison", Value: "from-bounce", Path: "/"})
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720\n/variant.m3u8\n")
			case "/variant.m3u8":
				bouncedVariantCookie.Store(r.Header.Get("Cookie"))
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:1,\n/seg.ts\n")
			default:
				http.NotFound(w, r)
			}
		}))
		defer srvA.Close()
		srvB = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, srvA.URL+"/bounced-master.m3u8", http.StatusFound)
		}))
		defer srvB.Close()

		relay := NewRelayServer(false)
		defer relay.Close()
		sess, err := relay.StartSession(context.Background(), StreamOptions{
			URL:          srvA.URL + "/master.m3u8",
			HLSPreselect: true,
			PreferredDPI: DPIHigh,
		})
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		defer sess.Stop()

		resp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatalf("GET variant: %v", err)
		}
		_ = resp.Body.Close()
		if got, _ := bouncedVariantCookie.Load().(string); strings.Contains(got, "poison") {
			t.Fatalf("A->B->A bounce cookie was stored/replayed: %q", got)
		}
	})
}

func TestRound15RelayStartupTimeoutBoundsExistingDialer(t *testing.T) {
	slowClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(1 * time.Second):
					return nil, context.DeadlineExceeded
				}
			},
		},
	}

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartHTTPProxySession(context.Background(), StreamOptions{
		URL:        "http://127.0.0.1:1/slow.ts",
		HTTPClient: slowClient,
		Timeout:    40 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartHTTPProxySession: %v", err)
	}
	defer sess.Stop()

	start := time.Now()
	resp, err := http.Get(sess.LocalURL)
	elapsed := time.Since(start)
	if err == nil {
		_ = resp.Body.Close()
	}
	if elapsed > 400*time.Millisecond {
		t.Fatalf("expected existing DialContext to be bounded by 40ms startup timeout, took %v", elapsed)
	}
}
