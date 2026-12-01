package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
)

func TestWave9LaneASourceRedirectPolicy(t *testing.T) {
	const origin = "https://subscription.example/list.m3u"
	for _, tc := range []struct {
		name, target string
		allow        bool
	}{
		{name: "loopback", target: "http://127.0.0.1/list.m3u"},
		{name: "private", target: "http://10.0.0.1/list.m3u"},
		{name: "metadata", target: "http://169.254.169.254/list.m3u"},
		{name: "non-HTTP", target: "ftp://cdn.example/list.m3u"},
		{name: "empty host", target: "https:///list.m3u"},
		{name: "public", target: "https://cdn.example/list.m3u", allow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hops []string
			client := &http.Client{Transport: wave6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				hops = append(hops, req.URL.String())
				if req.URL.String() == origin {
					return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {tc.target}}, Body: http.NoBody}, nil
				}
				if req.Header.Get("Authorization") != "" {
					t.Error("redirect forwarded the subscription authorization header")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("News,https://media.example/news.ts\n"))}, nil
			})}
			result, err := FetchRemote(t.Context(), client, origin, map[string]string{"Authorization": "Bearer fixture"})
			if tc.allow {
				if err != nil || len(result.Channels) != 1 || !slices.Equal(hops, []string{origin, tc.target}) {
					t.Fatalf("public redirect had hops %v, playlist %v, error %v", hops, result, err)
				}
			} else if !errors.Is(err, errRestrictedMediaRedirect) || !slices.Equal(hops, []string{origin}) {
				t.Fatalf("restricted redirect had hops %v, error %v", hops, err)
			}
		})
	}
}

func TestWave9LaneASourceClosesOwnedGuard(t *testing.T) {
	for _, path := range []string{"/success", "/redirect"} {
		t.Run(path[1:], func(t *testing.T) {
			closed := make(chan struct{}, 1)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redirect" {
					http.Redirect(w, r, "http://127.0.0.1/blocked", http.StatusFound)
					return
				}
				_, _ = io.WriteString(w, "ok")
			}))
			server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateClosed {
					select {
					case closed <- struct{}{}:
					default:
					}
				}
			}
			server.Start()
			defer server.Close()

			transport := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if addr != "192.0.2.1:80" {
					return nil, fmt.Errorf("unexpected dial: %s", addr)
				}
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://192.0.2.1"+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := doSourceRequest(client, req, false)
			if path == "/success" {
				if err != nil {
					t.Fatal(err)
				}
				_, readErr := io.Copy(io.Discard, resp.Body)
				closeErr := resp.Body.Close()
				if readErr != nil || closeErr != nil {
					t.Fatalf("response read error %v, close error %v", readErr, closeErr)
				}
			} else if !errors.Is(err, errRestrictedMediaRedirect) {
				t.Fatalf("redirect error = %v", err)
			}
			select {
			case <-closed:
			case <-time.After(2 * time.Second):
				t.Fatal("guarded connection stayed open")
			}
		})
	}
}

func TestWave9LaneAStalkerSeedValidation(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint, tokenInput string
	}{
		{"other host", "http://other.example/portal.php", "session"},
		{"other port", "http://portal.example:8080/portal.php", "session"},
		{"other scheme", "https://portal.example/portal.php", "session"},
		{"relative", "/portal.php", "session"},
		{"non-HTTP", "ftp://portal.example/portal.php", "session"},
		{"empty token", "http://portal.example/portal.php", " "},
		{"leading newline", "http://portal.example/portal.php", "\nsession"},
		{"carriage return", "http://portal.example/portal.php", "session\r"},
		{"NUL", "http://portal.example/portal.php", "ses\x00sion"},
		{"tab", "http://portal.example/portal.php", "ses\tsion"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &StalkerClient{PortalURL: "PORTAL.example/c"}
			const validEndpoint = "http://portal.example:80/portal.php"
			client.SeedSession(validEndpoint, " session ")
			if client.resolvedEndpoint != validEndpoint || client.token != "session" || !client.seededSession {
				t.Fatal("valid same-origin seed was rejected")
			}
			client.SeedSession(tc.endpoint, tc.tokenInput)
			if client.resolvedEndpoint != "" || client.token != "" || client.seededSession {
				t.Fatal("invalid seed left a cached session")
			}
		})
	}
}

func TestWave9LaneAStalkerHandshakeDiscardsInvalidTokens(t *testing.T) {
	for _, tc := range []struct {
		name, handshake, profile, fallback, want string
	}{
		{name: "invalid handshake", handshake: "\r\ninvalid", profile: "profile", want: "profile"},
		{name: "invalid profile", handshake: "handshake", profile: "invalid\x00", want: "handshake"},
		{name: "invalid fallback", fallback: "invalid\t"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const endpoint = "http://localhost/portal.php"
			var actions []string
			client := &StalkerClient{PortalURL: endpoint, Client: &http.Client{Transport: wave6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				query := req.URL.Query()
				action := query.Get("action")
				bearer := req.Header.Get("Authorization")
				var tok string
				switch {
				case action == "get_profile":
					tok = tc.profile
					if tc.name == "invalid handshake" && (bearer != "" || query.Get("token") != "") {
						t.Error("profile request reused the invalid handshake token")
					}
				case bearer == "Bearer profile":
					action = "profile handshake"
				case len(actions) > 0:
					action, tok = "fallback handshake", tc.fallback
				default:
					tok = tc.handshake
				}
				actions = append(actions, action)
				encoded, err := json.Marshal(tok)
				if err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"js":{"token":` + string(encoded) + `}}`))}, nil
			})}}
			client.SeedSession("http://other.example/portal.php", "session")
			got, err := client.ensureSession(t.Context())
			if tc.want != "" {
				if err != nil || got != endpoint || client.token != tc.want || client.seededSession {
					t.Fatalf("handshake endpoint = %q, token = %q, error = %v, actions = %v", got, client.token, err, actions)
				}
			} else {
				var sourceErr *model.SourceError
				if !errors.As(err, &sourceErr) || sourceErr.Kind != model.ErrKindAuth || client.token != "" ||
					!slices.Contains(actions, "fallback handshake") {
					t.Fatalf("invalid fallback error = %v, token = %q, actions = %v", err, client.token, actions)
				}
			}
		})
	}
}

func TestWave9LaneAImportRejectsRemoteShares(t *testing.T) {
	for _, input := range []string{
		"file://share.example/media/list.m3u",
		"file://192.0.2.13/media/list.m3u",
		"file://[2001:db8::1]/media/list.m3u",
		`\\share.example\media\list.m3u`,
		`\\?\UNC\share.example\media\list.m3u`,
		`\\.\unc\share.example\media\list.m3u`,
		`//share.example/media/list.m3u`,
		`//3221225997/media/list.m3u`,
		`//[2001:db8::1]/media/list.m3u`,
	} {
		t.Run(input, func(t *testing.T) {
			cfg, err := ImportLocalFile(input, "")
			var sourceErr *model.SourceError
			if cfg != nil || !errors.As(err, &sourceErr) || sourceErr.Kind != model.ErrKindInvalidContent || sourceErr.Err != nil {
				t.Fatalf("remote share policy returned config %v, error %v", cfg, err)
			}
		})
	}
	for _, local := range []string{`\\nas\media\list.m3u`, `//LOCALHOST/media/list.m3u`, `C:\media\list.m3u`, `\\?\C:\media\list.m3u`, `/media/list.m3u`} {
		if isRemotePlaylistSharePath(local) {
			t.Errorf("local path %q was rejected by the share policy", local)
		}
	}
}

func TestWave9LaneAMergeCapsAlternateRoutes(t *testing.T) {
	const limit = m3u.MaxSubChannelsPerChannel
	channels := make([]model.Channel, limit+2)
	for i := range channels {
		channels[i] = model.Channel{model.KeyName: "News", model.KeyURL: fmt.Sprintf("https://media.example/%d", i)}
	}
	result, err := BuildMergeResult([]*model.Config{{Channels: channels}})
	if err != nil || len(result.Channels) != 1 {
		t.Fatalf("merged playlist = %v, error = %v", result, err)
	}
	channel := result.Channels[0]
	routes := channel.SubChannels()
	if channel.URL() != channels[0].URL() || len(routes) != limit || channel.SubChannelCount() != limit || routes[limit-1].URL() != channels[limit].URL() {
		t.Fatalf("primary = %q, alternate count = %d, reported count = %d", channel.URL(), len(routes), channel.SubChannelCount())
	}
}

func TestWave9LaneAMergeKeepsUniqueSourceOrder(t *testing.T) {
	first := &model.Config{ID: "first", Channels: []model.Channel{{model.KeyName: "News", model.KeyURL: "https://first.example/news"}}}
	second := &model.Config{ID: "second", Channels: []model.Channel{{model.KeyName: "News", model.KeyURL: "https://second.example/news"}}}
	cfg, err := NewMergeConfig("", []string{"second", "first", "second", "missing", "first"}, []*model.Config{first, second})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.MergeSourceIDs, []string{"second", "first"}) || cfg.Channels[0].URL() != second.Channels[0].URL() {
		t.Fatalf("source order = %v, primary = %q", cfg.MergeSourceIDs, cfg.Channels[0].URL())
	}
}

func TestWave9LaneAPlaylistGuideURLsRequireHTTP(t *testing.T) {
	base, err := url.Parse("https://playlist.example/dir/list.m3u")
	if err != nil {
		t.Fatal(err)
	}
	got := resolvePlaylistURLTvgs(base, []string{
		"file://share.example/guide.xml", "ftp://guide.example/guide.xml", "https:///guide.xml",
		`https://guide.example/path\guide.xml`, `bad\guide.xml`,
		"https://guide.example/guide.xml\n", "https://guide.example/guide\u0085.xml",
		" guide.xml ", "https://playlist.example/dir/guide.xml",
		"//cdn.example/guide.xml", "HTTP://guide.example/guide.xml",
	})
	want := []string{"https://playlist.example/dir/guide.xml", "https://cdn.example/guide.xml", "HTTP://guide.example/guide.xml"}
	if !slices.Equal(got, want) {
		t.Fatalf("guide URLs = %q, want %q", got, want)
	}
	base.Scheme = "file"
	if got := resolvePlaylistURLTvgs(base, []string{"guide.xml", "//cdn.example/guide.xml"}); len(got) != 0 {
		t.Fatalf("non-HTTP base produced guide URLs %q", got)
	}
}
