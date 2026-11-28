package source

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"kankan/internal/model"
	"kankan/internal/netx"
)

func TestRound56HLSPlaylistStripsUTF8BOM(t *testing.T) {
	baseURL, err := url.Parse("https://cdn.example/live/master.m3u8?tok=abc123")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("plain playlist without EXT-X-DEFINE", func(t *testing.T) {
		raw := "\uFEFF#EXTM3U\r\n#EXT-X-VERSION:3\r\n#EXTINF:4.0,\r\nseg0.ts\r\n"
		expanded, vars := ExpandHLSPlaylistWithVariables(raw, baseURL, HLSVariables{})
		if strings.HasPrefix(expanded, "\uFEFF") {
			t.Fatalf("expanded playlist retained UTF-8 BOM: %q", expanded)
		}
		if !strings.HasPrefix(expanded, "#EXTM3U\n") || vars.Definitions() != "" {
			t.Fatalf("unexpected expansion: %q (defs=%q)", expanded, vars.Definitions())
		}
		var seen []string
		rewritten := RewriteProxyHLSPlaylist(raw, baseURL, func(absURL, ext string) string {
			seen = append(seen, absURL+"|"+ext)
			return "/p/tok" + ext
		})
		if !strings.HasPrefix(rewritten, "#EXTM3U\n") {
			t.Fatalf("rewritten playlist lost #EXTM3U header:\n%s", rewritten)
		}
		if want := []string{"https://cdn.example/live/seg0.ts|.ts"}; !slices.Equal(seen, want) {
			t.Fatalf("rewritten targets = %v, want %v", seen, want)
		}
	})

	t.Run("playlist with BOM and EXT-X-DEFINE", func(t *testing.T) {
		raw := "\uFEFF#EXTM3U\n#EXT-X-DEFINE:QUERYPARAM=\"tok\"\n#EXT-X-MEDIA:TYPE=AUDIO,URI=\"audio.m3u8?t={$tok}\"\n#EXT-X-STREAM-INF:BANDWIDTH=800000\nvariant.m3u8?t={$tok}\n"
		var seen []string
		rewritten := RewriteProxyHLSPlaylist(raw, baseURL, func(absURL, ext string) string {
			seen = append(seen, absURL+"|"+ext)
			return "/p/ok" + ext
		})
		if !strings.HasPrefix(rewritten, "#EXTM3U\n") || strings.Contains(rewritten, "\uFEFF") {
			t.Fatalf("rewritten playlist corrupted header or kept BOM:\n%s", rewritten)
		}
		want := []string{
			"https://cdn.example/live/audio.m3u8?t=abc123|.m3u8",
			"https://cdn.example/live/variant.m3u8?t=abc123|.m3u8",
		}
		if !slices.Equal(seen, want) {
			t.Fatalf("rewritten targets = %v, want %v", seen, want)
		}
	})
}

func TestRound56NoProxyWildcardDotSyntax(t *testing.T) {
	tests := []struct {
		name    string
		noProxy string
		rawURL  string
		want    bool
	}{
		{"wildcard matches subdomain", "*.example.com", "http://sub.example.com/live.m3u8", true},
		{"wildcard matches nested subdomain", "*.example.com", "https://a.b.example.com/live.m3u8", true},
		{"wildcard does not match parent domain", "*.example.com", "http://example.com/live.m3u8", false},
		{"wildcard does not match suffix collision", "*.example.com", "http://notexample.com/live.m3u8", false},
		{"wildcard with port matches same port", "*.example.com:8080", "http://sub.example.com:8080/live.m3u8", true},
		{"wildcard with port skips other port", "*.example.com:8080", "http://sub.example.com:9090/live.m3u8", false},
		{"leading dot matches subdomain only", ".example.com", "http://sub.example.com/live.m3u8", true},
		{"leading dot does not match parent", ".example.com", "http://example.com/live.m3u8", false},
		{"leading dot does not match suffix collision", ".example.com", "http://notexample.com/live.m3u8", false},
		{"bare wildcard dot does not match arbitrary host", "*.", "http://example.com/live.m3u8", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, err := url.Parse(tt.rawURL)
			if err != nil {
				t.Fatal(err)
			}
			got := matchesNoProxy(u.Scheme, u.Host, strings.ToLower(u.Hostname()), tt.noProxy)
			if got != tt.want {
				t.Errorf("matchesNoProxy(%q, %q) = %t, want %t", tt.noProxy, tt.rawURL, got, tt.want)
			}
		})
	}

	resetRound55ProxyEnv(t)
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:8920")
	t.Setenv("NO_PROXY", "*.example.com")
	checkRound55Proxy(t, "http://sub.example.com/ch.m3u8", "", SystemProxyDynamic, CaptureSystemProxySnapshot().ProxyFunc())
	checkRound55Proxy(t, "http://example.com/ch.m3u8", "http://127.0.0.1:8920", SystemProxyDynamic, CaptureSystemProxySnapshot().ProxyFunc())
	checkRound55Proxy(t, "http://notexample.com/ch.m3u8", "http://127.0.0.1:8920", SystemProxyDynamic, CaptureSystemProxySnapshot().ProxyFunc())
}

func TestRound56ParseProxyURLRedactsCredentialsOnError(t *testing.T) {
	secrets := []string{
		"s3cr3tPass",
		"p/a?s#s@word",
		"tok://secret",
		"onlySecretToken",
	}
	cases := []struct {
		name      string
		proxyType string
		rawAddr   string
		secret    string
	}{
		{"malformed port with scheme", "HTTP", "http://alice:s3cr3tPass@proxy.example:badport", "s3cr3tPass"},
		{"empty port with scheme", "HTTP", "http://alice:s3cr3tPass@proxy.example:", "s3cr3tPass"},
		{"no scheme trailing colon", "HTTP", "alice:s3cr3tPass@proxy.example:", "s3cr3tPass"},
		{"unescaped slash query hash at in password", "HTTP", "http://alice:p/a?s#s@word@proxy.example:", "p/a?s#s@word"},
		{"unescaped slash query hash without scheme", "SOCKS5", "alice:p/a?s#s@word@[::1", "p/a?s#s@word"},
		{"scheme-like token inside password", "HTTP", "alice:tok://secret@proxy.example:", "tok://secret"},
		{"empty username with password", "HTTP", "http://:s3cr3tPass@proxy.example:", "s3cr3tPass"},
		{"username-only token with malformed host", "HTTP", "http://onlySecretToken@proxy.example:", "onlySecretToken"},
		{"missing host after at", "SOCKS5", "socks5://alice:s3cr3tPass@", "s3cr3tPass"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := ParseProxyURL(tc.proxyType, tc.rawAddr)
			if err == nil {
				t.Fatalf("ParseProxyURL(%q, %q) unexpectedly succeeded: %v", tc.proxyType, tc.rawAddr, u)
			}
			msg := err.Error()
			for _, sec := range secrets {
				if strings.Contains(msg, sec) {
					t.Errorf("error leaked secret %q in %q", sec, msg)
				}
			}
			if !strings.Contains(msg, "***") {
				t.Errorf("expected redacted marker *** in error %q", msg)
			}
		})
	}
}

func TestRound56MediaSubprocessProxyEnvLoopbackShortCircuit(t *testing.T) {
	resetRound55ProxyEnv(t)
	savedNative := nativeSystemProxy
	t.Cleanup(func() { nativeSystemProxy = savedNative })
	var nativeCalls atomic.Int32
	nativeSystemProxy = func(req *http.Request) (*url.URL, error) {
		nativeCalls.Add(1)
		return url.Parse("http://127.0.0.1:8899")
	}

	targets := []string{
		"http://127.0.0.1:18080/live.m3u8",
		"http://127.0.0.2:18080/live.m3u8",
		"http://[::1]:18080/live.m3u8",
		"http://localhost:18080/live.m3u8",
		"https://sub.localhost:8443/live.m3u8",
	}
	baseEnv := []string{
		"PATH=/usr/bin",
		"HTTP_PROXY=http://ambient.invalid:8080",
		"http_proxy=http://ambient.invalid:8080",
		"HTTPS_PROXY=http://ambient.invalid:8080",
		"https_proxy=http://ambient.invalid:8080",
		"ALL_PROXY=socks5://ambient.invalid:1080",
	}
	wantEnv := netx.LocalLoopbackDirectEnv(baseEnv)
	for _, target := range targets {
		t.Run(target, func(t *testing.T) {
			env, cleanup, err := MediaSubprocessProxyEnv(baseEnv, target, "", true, false, false)
			if err != nil {
				t.Fatalf("MediaSubprocessProxyEnv(%q): %v", target, err)
			}
			defer cleanup()
			for _, entry := range env {
				k, _, _ := strings.Cut(entry, "=")
				switch strings.ToLower(k) {
				case "http_proxy", "https_proxy", "all_proxy":
					t.Errorf("loopback target %q unexpectedly received %q", target, entry)
				}
			}
			if !slices.Equal(env, wantEnv) {
				t.Errorf("loopback target %q env = %v, want %v", target, env, wantEnv)
			}
		})
	}
	if nativeCalls.Load() != 0 {
		t.Errorf("nativeSystemProxy called %d times for loopback relay targets, want 0", nativeCalls.Load())
	}
}

func TestRound56StalkerPreservesAuthErrors(t *testing.T) {
	t.Run("handshake empty token preserves ErrKindAuth with MAC hint across fallback probes", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/server/load.php" {
				// Valid Stalker endpoint rejecting the MAC by returning empty token.
				_, _ = io.WriteString(w, `{"js":{"token":""}}`)
				return
			}
			// Fallback endpoints (/portal.php, /stalker_portal/server/load.php) do not exist.
			http.NotFound(w, r)
		}))
		t.Cleanup(srv.Close)

		sc := &StalkerClient{PortalURL: srv.URL + "/c", MAC: "00:1A:79:00:00:01", Client: srv.Client()}
		_, err := sc.FetchLive(context.Background())
		var se *model.SourceError
		if !errors.As(err, &se) {
			t.Fatalf("FetchLive error = %T (%v), want *model.SourceError", err, err)
		}
		if se.Kind != model.ErrKindAuth || !strings.Contains(se.Detail, "MAC") {
			t.Fatalf("SourceError = %+v, want ErrKindAuth with MAC hint", se)
		}
	})

	t.Run("handshake HTTP 401 preserves ErrKindAuth", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/portal.php" {
				http.Error(w, "denied", http.StatusUnauthorized)
				return
			}
			http.NotFound(w, r)
		}))
		t.Cleanup(srv.Close)

		sc := &StalkerClient{PortalURL: srv.URL + "/portal.php", MAC: "00:1A:79:00:00:02", Client: srv.Client()}
		_, err := sc.FetchLive(context.Background())
		var se *model.SourceError
		if !errors.As(err, &se) || se.Kind != model.ErrKindAuth || se.StatusCode != http.StatusUnauthorized {
			t.Fatalf("FetchLive error = %+v, want ErrKindAuth (401)", err)
		}
	})

	t.Run("get_all_channels persistent auth rejection preserves ErrKindAuth", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("action") {
			case "handshake":
				_, _ = io.WriteString(w, `{"js":{"token":"tok-1"}}`)
			case "get_profile", "get_main_info", "get_genres":
				_, _ = io.WriteString(w, `{"js":{}}`)
			case "get_all_channels":
				_, _ = io.WriteString(w, `{"js":{"error":"Authorization failed"}}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		sc := &StalkerClient{PortalURL: srv.URL + "/portal.php", MAC: "00:1A:79:00:00:03", Client: srv.Client()}
		_, err := sc.FetchLive(context.Background())
		var se *model.SourceError
		if !errors.As(err, &se) || se.Kind != model.ErrKindAuth {
			t.Fatalf("FetchLive error = %+v, want ErrKindAuth", err)
		}
	})
}

func TestRound56XtreamRejectsNonObjectUserInfo(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"missing user_info", `{}`},
		{"null user_info", `{"user_info":null}`},
		{"array user_info", `{"user_info":[]}`},
		{"string user_info", `{"user_info":"bad"}`},
		{"number user_info", `{"user_info":123}`},
		{"bool user_info", `{"user_info":true}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("action") == "" {
					_, _ = io.WriteString(w, tc.body)
					return
				}
				t.Errorf("unexpected follow-up action %q after invalid user_info", r.URL.Query().Get("action"))
				_, _ = io.WriteString(w, `[]`)
			}))
			t.Cleanup(srv.Close)

			xc := &XtreamClient{ServerURL: srv.URL, Username: "u", Password: "p", Client: srv.Client()}
			_, err := xc.FetchLive(context.Background())
			var se *model.SourceError
			if !errors.As(err, &se) || se.Kind != model.ErrKindAuth || se.Stage != "account" {
				t.Fatalf("FetchLive(%s) = %v, want ErrKindAuth at stage account", tc.body, err)
			}
		})
	}
}

func TestRound56LANUploadCapsFilenameFallbackTitleUTF8Safely(t *testing.T) {
	var stored atomic.Value
	srv, base := r55srcUploadServer(t, func(title string, raw []byte) error {
		stored.Store(title)
		return nil
	})

	longUTF8Name := strings.Repeat("台", 2000) + ".m3u" // 6004 bytes, 3-byte runes
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("token", srv.Token()); err != nil {
		t.Fatal(err)
	}
	fw, err := mw.CreateFormFile("file", longUTF8Name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write([]byte("#EXTM3U\n#EXTINF:-1,CCTV-1\nhttp://example.com/1.m3u8\n")); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Post(base+"/upload", mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatalf("POST /upload: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d (%s), want 200", resp.StatusCode, string(b))
	}
	got, _ := stored.Load().(string)
	if len(got) == 0 || len(got) > lanTitleMaxBytes {
		t.Fatalf("fallback title length = %d bytes, want 1..%d", len(got), lanTitleMaxBytes)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("fallback title is not valid UTF-8")
	}
	if wantLen := (lanTitleMaxBytes / len("台")) * len("台"); len(got) != wantLen {
		t.Fatalf("fallback title byte length = %d, want %d (exact rune boundary)", len(got), wantLen)
	}
}

func TestRound56MergeResolvesMemberRelativeEPGURLsAndNilGuard(t *testing.T) {
	if got := ResolveConfigEPGURL(nil); got != "" {
		t.Fatalf("ResolveConfigEPGURL(nil) = %q, want empty", got)
	}

	memberA := &model.Config{
		ID:        "member-a",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://provider-a.example/sub/list.m3u",
		EPGURL:    "/guides/explicit.xml",
		URLTvgs:   []string{"relative.xml", "//cdn.example/proto-rel.xml", "/guides/explicit.xml"},
		Channels: []model.Channel{
			{model.KeyName: "CCTV-1", model.KeyURL: "http://a.example/1.m3u8", model.KeyTvgID: "cctv1-a"},
		},
	}
	memberB := &model.Config{
		ID:        "member-b",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://provider-b.example/lists/tv.m3u",
		URLTvgs:   []string{"guide-b.xml", "https://abs.example/epg.xml"},
		Channels: []model.Channel{
			{model.KeyName: "CCTV-1", model.KeyURL: "http://b.example/1.m3u8", model.KeyTvgID: "cctv1-b"},
		},
	}

	res, err := BuildMergeResult([]*model.Config{memberA, memberB})
	if err != nil {
		t.Fatalf("BuildMergeResult: %v", err)
	}
	wantGuides := []string{
		"https://provider-a.example/guides/explicit.xml",
		"https://provider-a.example/sub/relative.xml",
		"https://cdn.example/proto-rel.xml",
		"https://provider-b.example/lists/guide-b.xml",
		"https://abs.example/epg.xml",
	}
	if !slices.Equal(res.URLTvgs, wantGuides) {
		t.Fatalf("merged URLTvgs = %q, want %q", res.URLTvgs, wantGuides)
	}
	if len(res.Channels) != 1 || res.Channels[0][model.KeyMergeSourceID] != "member-a" {
		t.Fatalf("merged primary channel = %+v", res.Channels)
	}
	subs := res.Channels[0].SubChannels()
	if len(subs) != 1 || subs[0][model.KeyMergeSourceID] != "member-b" {
		t.Fatalf("merged sub-channels = %+v", subs)
	}
}
