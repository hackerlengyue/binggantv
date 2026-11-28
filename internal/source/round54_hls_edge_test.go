package source_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"kankan/internal/player"
	"kankan/internal/source"
)

func TestRound54HLSURISchemeAndAttributeBoundaries(t *testing.T) {
	base := &url.URL{Scheme: "https", Host: "example.test", Path: "/hls/master.m3u8", RawQuery: "%74oken=ab+cd%2Fef%3D"}
	playlist := `#EXTM3U
#EXT-X-DEFINE:QUERYPARAM="token"
#EXT-X-KEY:METHOD=AES-128,URI="data:text/plain,ab+cd"
#EXT-X-SESSION-KEY:METHOD=SAMPLE-AES,URI="skd://service/%2f"
#EXT-X-MAP:URI="urn:example:map"
#EXT-X-MEDIA:TYPE=AUDIO,URI="blob:https://example.test/audio"
#EXT-X-KEY:METHOD=AES-128,X-ASSET-URI="same.key" URI="same.key?token={$token}"
#EXT-X-MAP:URI="//cdn.example.test/init.mp4"
#EXTINF:2,
segment.ts?token={$token}
`
	var registered []string
	rewritten := source.RewriteProxyHLSPlaylist(playlist, base, func(upstream, ext string) string {
		registered = append(registered, upstream)
		return fmt.Sprintf("/p/%d%s", len(registered), ext)
	})
	want := []string{
		"https://example.test/hls/same.key?token=ab+cd/ef=",
		"https://cdn.example.test/init.mp4",
		"https://example.test/hls/segment.ts?token=ab+cd/ef=",
	}
	if strings.Join(registered, "\n") != strings.Join(want, "\n") {
		t.Errorf("registered URLs = %v, want %v", registered, want)
	}
	for _, want := range []string{
		`URI="data:text/plain,ab+cd"`, `URI="skd://service/%2f"`, `URI="urn:example:map"`,
		`URI="blob:https://example.test/audio"`, `X-ASSET-URI="same.key" URI="/p/1.ts"`,
	} {
		if !strings.Contains(rewritten, want) {
			t.Errorf("missing %q in rewritten playlist:\n%s", want, rewritten)
		}
	}
}

func TestRound54ForwardHLSDeliveryDirectivesReplacesStaleValues(t *testing.T) {
	const preserved = "token=abc+def%2f&flag&repeat=a&repeat=b"
	for _, tc := range []struct {
		name     string
		incoming url.Values
		tail     string
		blocking bool
	}{
		{name: "ordinary request"},
		{name: "sequence", incoming: url.Values{"_HLS_msn": {"50", "51"}}, tail: "&_HLS_msn=50", blocking: true},
		{name: "part", incoming: url.Values{"_HLS_part": {"0"}}, tail: "&_HLS_part=0", blocking: true},
		{name: "skip", incoming: url.Values{"_HLS_skip": {"v2"}, "other": {"ignored"}}, tail: "&_HLS_skip=v2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := &url.URL{RawQuery: "%5FHLS_msn=6&" + preserved + "&_HLS_msn=7&_HLS_part=2&_HLS_skip=YES"}
			if blocking := source.ForwardHLSDeliveryDirectives(target, tc.incoming); target.RawQuery != preserved+tc.tail || blocking != tc.blocking {
				t.Errorf("raw query = %q, blocking = %t, want %q and %t", target.RawQuery, blocking, preserved+tc.tail, tc.blocking)
			}
		})
	}
}

func TestRound54ProxiesAllowBlockingHLSReloads(t *testing.T) {
	const startupTimeout = 250 * time.Millisecond
	for _, proxyType := range []string{"player relay", "same-origin subprocess proxy"} {
		t.Run(proxyType, func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				switch r.URL.Path {
				case "/live.m3u8":
					if r.URL.RawQuery == "sig=ab+cd%2f&_HLS_msn=42" {
						select {
						case <-r.Context().Done():
							return
						case <-time.After(2 * startupTimeout):
						}
						fmt.Fprint(w, "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:42\n")
						return
					}
					if r.URL.RawQuery != "sig=ab+cd%2f" {
						http.Error(w, "stale directives on initial playlist", http.StatusBadRequest)
						return
					}
					fmt.Fprint(w, "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:41\n#EXT-X-RENDITION-REPORT:URI=\"alternate.m3u8?_HLS_msn=40&_HLS_part=1\",LAST-MSN=41\n")
				case "/alternate.m3u8":
					if r.URL.RawQuery != "" {
						http.Error(w, "stale directives on alternate playlist", http.StatusBadRequest)
						return
					}
					fmt.Fprint(w, "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:41\n")
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(origin.Close)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			target := origin.URL + "/live.m3u8?sig=ab+cd%2f&_HLS_msn=40&_HLS_part=3&_HLS_skip=YES"
			var localURL string
			if proxyType == "player relay" {
				relay := player.NewRelayServer(false)
				t.Cleanup(func() { _ = relay.Close() })
				sess, err := relay.StartSession(ctx, player.StreamOptions{URL: target, DisableSystemProxy: true, Timeout: startupTimeout})
				if err != nil {
					t.Fatal(err)
				}
				localURL = sess.LocalURL
			} else {
				// The subprocess proxy clones DefaultTransport at startup.
				base := http.DefaultTransport
				short := base.(*http.Transport).Clone()
				short.ResponseHeaderTimeout = startupTimeout
				http.DefaultTransport = short
				local, stop, err := source.StartSameOriginHTTPProxyWithOptions(ctx, target, source.SameOriginProxyOptions{DisableSystemProxy: true})
				http.DefaultTransport = base
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(stop)
				localURL = local
			}
			initial := round53ProxyRequest(t, ctx, localURL, http.StatusOK)
			alternate := regexp.MustCompile(`#EXT-X-RENDITION-REPORT:URI="([^"]+)"`).FindStringSubmatch(initial)
			if len(alternate) != 2 {
				t.Fatalf("missing rendition report in %s", initial)
			}
			local, err := url.Parse(localURL)
			if err != nil {
				t.Fatal(err)
			}
			ref, err := local.Parse(alternate[1])
			if err != nil {
				t.Fatal(err)
			}
			round53ProxyRequest(t, ctx, ref.String(), http.StatusOK)
			query := local.Query()
			query.Set("_HLS_msn", "42")
			local.RawQuery = query.Encode()
			updated := round53ProxyRequest(t, ctx, local.String(), http.StatusOK)
			if !strings.Contains(updated, "#EXT-X-MEDIA-SEQUENCE:42\n") {
				t.Fatalf("blocking reload returned %s", updated)
			}
		})
	}
}
