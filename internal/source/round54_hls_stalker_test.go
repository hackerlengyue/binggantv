package source_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"kankan/internal/player"
	"kankan/internal/source"
)

func TestRound54HLSProxyImportsVariables(t *testing.T) {
	for _, proxyType := range []string{"player relay", "same-origin proxy"} {
		t.Run(proxyType, func(t *testing.T) {
			for _, definition := range []string{`NAME="stem",VALUE="demo-a"`, `QUERYPARAM="stem"`} {
				t.Run(definition, func(t *testing.T) {
					origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						switch r.URL.Path {
						case "/master.m3u8":
							stem := "demo%2Da"
							if r.URL.Query().Get("_HLS_msn") == "1" {
								stem = "demo%2Db"
							}
							http.Redirect(w, r, "/demo-b/master.m3u8?stem="+stem, http.StatusFound)
						case "/demo-b/master.m3u8":
							resolvedDefinition := definition
							if r.URL.Query().Get("stem") == "demo-b" {
								resolvedDefinition = strings.ReplaceAll(definition, "demo-a", "demo-b")
							}
							fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:11\n#EXT-X-STREAM-INF:BANDWIDTH=100000\nmedia.m3u8\n#EXT-X-DEFINE:%s\n", resolvedDefinition)
						case "/demo-b/media.m3u8":
							http.Redirect(w, r, "/demo-b/media/index.m3u8", http.StatusFound)
						case "/demo-b/media/index.m3u8":
							fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:8\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n{$stem}.ts\n#EXT-X-DEFINE:IMPORT=\"stem\"\n#EXT-X-ENDLIST\n")
						case "/demo-b/media/demo-a.ts", "/demo-b/media/demo-b.ts":
							fmt.Fprint(w, strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/demo-b/media/"), ".ts"))
						default:
							http.NotFound(w, r)
						}
					}))
					t.Cleanup(origin.Close)

					var localURL string
					target := origin.URL + "/master.m3u8"
					if proxyType == "player relay" {
						relay := player.NewRelayServer(false)
						t.Cleanup(func() { _ = relay.Close() })
						session, err := relay.StartHTTPProxySession(t.Context(), player.StreamOptions{URL: target, DisableSystemProxy: true})
						if err != nil {
							t.Fatal(err)
						}
						localURL = session.LocalURL
					} else {
						var stop func()
						var err error
						localURL, stop, err = source.StartSameOriginHTTPProxyWithOptions(t.Context(), target, source.SameOriginProxyOptions{DisableSystemProxy: true})
						if err != nil {
							t.Fatal(err)
						}
						t.Cleanup(stop)
					}

					master := round53ProxyRequest(t, t.Context(), localURL, http.StatusOK)
					firstMedia := round54PlaylistReference(t, localURL, master)
					reloadURL, err := url.Parse(localURL)
					if err != nil {
						t.Fatal(err)
					}
					query := reloadURL.Query()
					query.Set("_HLS_msn", "1")
					reloadURL.RawQuery = query.Encode()
					reload := round53ProxyRequest(t, t.Context(), reloadURL.String(), http.StatusOK)
					secondMedia := round54PlaylistReference(t, localURL, reload)
					if firstMedia == secondMedia {
						t.Fatal("different parent scopes reused the same child reference")
					}
					if strings.Contains(master, "QUERYPARAM=") || strings.Contains(reload, "QUERYPARAM=") {
						t.Fatalf("master retains its upstream QUERYPARAM:\n%s\n%s", master, reload)
					}
					for _, tc := range []struct{ mediaURL, want string }{{firstMedia, "demo-a"}, {secondMedia, "demo-b"}} {
						media := round53ProxyRequest(t, t.Context(), tc.mediaURL, http.StatusOK)
						segmentURL := round54PlaylistReference(t, tc.mediaURL, media)
						if got := round53ProxyRequest(t, t.Context(), segmentURL, http.StatusOK); got != tc.want {
							t.Fatalf("segment = %q, want %q", got, tc.want)
						}
						if strings.Contains(media, "IMPORT=") {
							t.Fatalf("media playlist retains its upstream IMPORT:\n%s", media)
						}
					}
				})
			}
		})
	}
}

func round54PlaylistReference(t *testing.T, baseURL, playlist string) string {
	t.Helper()
	base, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(playlist) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			ref, err := base.Parse(line)
			if err != nil {
				t.Fatal(err)
			}
			return ref.String()
		}
	}
	t.Fatalf("no reference in playlist:\n%s", playlist)
	return ""
}

func TestRound54StalkerRefreshesEachExpiredSession(t *testing.T) {
	var handshakes, links atomic.Int32
	portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/portal.php" {
			http.Redirect(w, r, "/demo-a?"+r.URL.RawQuery, http.StatusFound)
			return
		}
		q := r.URL.Query()
		switch q.Get("action") {
		case "handshake":
			fmt.Fprintf(w, `{"js":{"token":"demo-a-%d"}}`, handshakes.Add(1))
		case "get_profile":
			io.WriteString(w, `{"js":{}}`)
		case "create_link":
			links.Add(1)
			want := map[string]string{"demo-a": "demo-a-1", "demo-b": "demo-a-2"}[q.Get("cmd")]
			if want == "" || q.Get("token") != want || r.Header.Get("Authorization") != "Bearer "+want {
				http.Error(w, "expired", http.StatusUnauthorized)
				return
			}
			fmt.Fprintf(w, `{"js":{"cmd":"ffmpeg http://127.0.0.1/%s.ts"}}`, q.Get("cmd"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(portal.Close)

	client := &source.StalkerClient{PortalURL: portal.URL + "/portal.php", Client: portal.Client()}
	client.SeedSession(client.PortalURL, "demo-b")
	for _, cmd := range []string{"demo-a", "demo-b"} {
		want := "http://127.0.0.1/" + cmd + ".ts"
		if got, err := client.CreateLink(t.Context(), cmd); err != nil || got != want {
			t.Fatalf("CreateLink(%q) = %q, %v, want %q", cmd, got, err, want)
		}
	}
	if handshakes.Load() != 2 || links.Load() != 4 {
		t.Fatalf("handshakes = %d, links = %d, want 2 and 4", handshakes.Load(), links.Load())
	}
	if _, err := client.CreateLink(t.Context(), "demo-a"); err == nil {
		t.Fatal("expected the portal to reject both attempted tokens")
	}
	if handshakes.Load() != 3 || links.Load() != 6 {
		t.Fatalf("handshakes = %d, links = %d after persistent rejection, want 3 and 6", handshakes.Load(), links.Load())
	}
}

func TestRound54HLSExpansionUsesQuotedValuesAndExplicitImports(t *testing.T) {
	_, parent := source.ExpandHLSPlaylistWithVariables(`#EXTM3U
#EXT-X-DEFINE:NAME="stem",VALUE="demo-a"
#EXT-X-DEFINE:NAME="unused",VALUE="demo-b"
`, nil, source.HLSVariables{})
	media := `#EXTM3U
#EXT-X-DATERANGE:ID="{$stem},demo-b",CLASS="{$stem}",X-NAME="{$unused}",X-UNQUOTED={$stem}
#EXTINF:2,"{$stem}"
{$stem}.ts
#EXT-X-DEFINE:IMPORT="stem"
#EXT-X-DEFINE:NAME="demo-b",VALUE="{$stem}"
`
	want := `#EXTM3U
#EXT-X-DATERANGE:ID="demo-a,demo-b",CLASS="demo-a",X-NAME="{$unused}",X-UNQUOTED={$stem}
#EXTINF:2,"{$stem}"
demo-a.ts
#EXT-X-DEFINE:IMPORT="stem"
#EXT-X-DEFINE:NAME="demo-b",VALUE="{$stem}"
`
	if got := source.ExpandHLSPlaylistURIs(media, nil, parent); got != want {
		t.Fatalf("expanded playlist:\n%s\nwant:\n%s", got, want)
	}
}

func TestRound54StalkerRefreshesOnPortalAuthResponse(t *testing.T) {
	var handshakes, requests atomic.Int32
	portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "handshake":
			handshakes.Add(1)
			if r.Header.Get("Authorization") != "" {
				t.Error("handshake carried the rejected Authorization header")
			}
			io.WriteString(w, `{"js":{"token":"demo-a"}}`)
		case "get_profile", "get_main_info", "get_genres":
			io.WriteString(w, `{"js":{}}`)
		case "get_all_channels":
			requests.Add(1)
			if r.Header.Get("Authorization") == "Bearer demo-b" {
				io.WriteString(w, `{"js":{"error":"Token expired"}}`)
				return
			}
			io.WriteString(w, `{"js":{"data":[{"id":"1","name":"demo-a","cmd":"ffmpeg http://127.0.0.1/demo-a.ts"}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(portal.Close)

	client := &source.StalkerClient{PortalURL: portal.URL + "/portal.php", MAC: "00:00:00:00:00:01", Client: portal.Client()}
	client.SeedSession(client.PortalURL, "demo-b")
	playlist, err := client.FetchLive(t.Context())
	if err != nil || len(playlist.Channels) != 1 || playlist.Channels[0].Name() != "demo-a" {
		t.Fatalf("FetchLive = %+v, %v", playlist, err)
	}
	if handshakes.Load() != 1 || requests.Load() != 2 {
		t.Fatalf("handshakes = %d, channel requests = %d, want 1 and 2", handshakes.Load(), requests.Load())
	}
}
