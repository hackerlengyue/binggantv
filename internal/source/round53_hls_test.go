package source_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/player"
	"kankan/internal/source"
)

func round53ProxyRequest(t *testing.T, ctx context.Context, rawURL string, status int) string {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != status {
		t.Fatalf("GET %s: HTTP %d, %v, body=%q", rawURL, resp.StatusCode, err, body)
	}
	return string(body)
}

func TestRound53HLSProxyVariablesAndDeliveryDirectives(t *testing.T) {
	for _, proxyType := range []string{"player relay", "same-origin subprocess proxy"} {
		t.Run(proxyType, func(t *testing.T) {
			var playlists, reloads atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/demo-a/index.m3u8":
					playlists.Add(1)
					q := r.URL.Query()
					if q.Get("t") != "demo-b" || q.Has("unrelated") ||
						!strings.Contains(r.URL.RawQuery, "retained=demo-c%2fdemo-a&t=demo-b") {
						http.Error(w, "upstream query changed", http.StatusBadRequest)
						return
					}
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					sequence := "20"
					if q.Get("_HLS_msn") == "21" && len(q["_HLS_msn"]) == 1 &&
						q.Get("_HLS_part") == "0" && q.Get("_HLS_skip") == "YES" {
						reloads.Add(1)
						sequence = "21"
					}
					fmt.Fprintf(w, `#EXTM3U
#EXT-X-VERSION:11
#EXT-X-DEFINE:NAME="demo",VALUE="demo-b"
#EXT-X-DEFINE:QUERYPARAM="part"
#EXT-X-TARGETDURATION:2
#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES,CAN-SKIP-UNTIL=12
#EXT-X-PART-INF:PART-TARGET=1
#EXT-X-MEDIA-SEQUENCE:%s
#EXT-X-PART:DURATION=1.0,URI="{$part}0.ts"
#EXTINF:2,
{$demo}0.ts
`, sequence)
				case "/demo-a/demo-b0.ts", "/demo-a/demo-c0.ts":
					w.Header().Set("Content-Type", "video/mp2t")
					fmt.Fprint(w, r.URL.Path)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(origin.Close)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			target := origin.URL + "/demo-a/index.m3u8?retained=demo-c%2fdemo-a&t=demo-b&part=demo-c&_HLS_msn=19"
			var localURL string
			if proxyType == "player relay" {
				r := player.NewRelayServer(false)
				t.Cleanup(func() { _ = r.Close() })
				sess, err := r.StartSession(ctx, player.StreamOptions{URL: target, DisableSystemProxy: true})
				if err != nil {
					t.Fatal(err)
				}
				localURL = sess.LocalURL
			} else {
				local, stop, err := source.StartSameOriginHTTPProxyWithOptions(ctx, target, source.SameOriginProxyOptions{DisableSystemProxy: true})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(stop)
				localURL = local
			}
			initial := round53ProxyRequest(t, ctx, localURL, http.StatusOK)
			if !strings.Contains(initial, "#EXT-X-MEDIA-SEQUENCE:20\n") || !strings.Contains(initial, "CAN-BLOCK-RELOAD=YES") {
				t.Fatalf("unexpected initial playlist\n%s", initial)
			}
			local, err := url.Parse(localURL)
			if err != nil {
				t.Fatal(err)
			}
			query := local.Query()
			query.Set("_HLS_msn", "21")
			query.Set("_HLS_part", "0")
			query.Set("_HLS_skip", "YES")
			query.Set("unrelated", "demo-a")
			local.RawQuery = query.Encode()
			updated := round53ProxyRequest(t, ctx, local.String(), http.StatusOK)
			if !strings.Contains(updated, "#EXT-X-MEDIA-SEQUENCE:21\n") || reloads.Load() != 1 {
				t.Fatalf("expected a single sequence-21 reload, got %d\n%s", reloads.Load(), updated)
			}
			partMatch := regexp.MustCompile(`#EXT-X-PART:[^\n]*URI="([^"]+)"`).FindStringSubmatch(updated)
			if len(partMatch) != 2 {
				t.Fatalf("missing part URI:\n%s", updated)
			}
			var segment string
			for line := range strings.Lines(updated) {
				if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
					segment = line
				}
			}
			for _, tc := range []struct{ path, want string }{
				{segment, "/demo-a/demo-b0.ts"}, {partMatch[1], "/demo-a/demo-c0.ts"},
			} {
				ref, err := local.Parse(tc.path)
				if err != nil || tc.path == "" {
					t.Fatalf("invalid proxy reference %q: %v", tc.path, err)
				}
				if body := round53ProxyRequest(t, ctx, ref.String(), http.StatusOK); body != tc.want {
					t.Fatalf("proxy reference %s returned %q, want %q", tc.path, body, tc.want)
				}
			}

			if query.Has("t") {
				query.Set("t", "demo-a")
				local.RawQuery = query.Encode()
			} else {
				local.Path = "/p/demo-a.m3u8"
			}
			before := playlists.Load()
			round53ProxyRequest(t, ctx, local.String(), http.StatusForbidden)
			if playlists.Load() != before {
				t.Fatal("unknown proxy token reached the origin")
			}
		})
	}
}

func TestRound53VersionEightHLSDefine(t *testing.T) {
	base, err := url.Parse("http://127.0.0.1/demo-a/index.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	var registered []string
	source.RewriteProxyHLSPlaylist(`#EXTM3U
#EXT-X-VERSION:8
#EXT-X-DEFINE:NAME="demo",VALUE="demo-b"
#EXT-X-KEY:METHOD=AES-128,URI="{$demo}.key"
#EXTINF:2,
{$demo}0.ts
#EXT-X-ENDLIST
`, base, func(absURL, _ string) string {
		registered = append(registered, absURL)
		return "/demo-a"
	})
	want := []string{"http://127.0.0.1/demo-a/demo-b.key", "http://127.0.0.1/demo-a/demo-b0.ts"}
	if strings.Join(registered, "\n") != strings.Join(want, "\n") {
		t.Fatalf("registered %q, want %q", registered, want)
	}
}
