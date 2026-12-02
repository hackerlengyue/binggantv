package player

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/source"
)

func TestWave9B1HLSPreselectChecksRedirectBeforeTransport(t *testing.T) {
	const entry = "https://tv.example/master.m3u8"
	for _, target := range []string{
		"http://127.0.0.1/playlist.m3u8",
		"http://169.254.169.254/playlist.m3u8",
		"https:/hostless.m3u8",
		"file:///fixture.m3u8",
	} {
		t.Run(target, func(t *testing.T) {
			rt := round28ProbeTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != entry {
					t.Errorf("transport received a rejected redirect to %q", req.URL)
					return nil, errors.New("unexpected request")
				}
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {target}},
					Body:       http.NoBody,
					Request:    req,
				}, nil
			})
			res, err := ResolveHLSPreselect(t.Context(), &http.Client{Transport: rt}, entry, DPIMain, nil, "")
			if res != nil || !errors.Is(err, source.ErrHLSDisallowedURI) {
				t.Fatalf("resolution = %+v, %v, want disallowed URI", res, err)
			}
		})
	}
}

func TestWave9B1HLSPreselectInstallsGuardedDialer(t *testing.T) {
	dialChecked := errors.New("fixture stopped the guarded dial")
	transport := &http.Transport{
		DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
			if addr != "8.8.8.8:443" {
				t.Errorf("dial address = %q", addr)
			}
			return nil, dialChecked
		},
		DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("the unguarded TLS dialer ran")
		},
	}
	res, err := ResolveHLSPreselect(t.Context(), &http.Client{Transport: transport}, "https://8.8.8.8/master.m3u8", DPIMain, nil, "")
	if res != nil || !errors.Is(err, dialChecked) {
		t.Fatalf("resolution = %+v, %v, want guarded dial error", res, err)
	}
}

func TestWave9B1HLSPreselectValidatesEmittedURIs(t *testing.T) {
	const entry = "https://tv.example/master.m3u8"
	base, err := url.Parse(entry)
	if err != nil {
		t.Fatal(err)
	}
	const stream = "#EXT-X-STREAM-INF:BANDWIDTH=1000"
	const media = "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio\",NAME=\"main\",URI="
	const key = "#EXT-X-SESSION-KEY:METHOD=SAMPLE-AES,URI="
	for _, tc := range []struct {
		name    string
		content string
	}{
		{"file variant", stream + "\nfile:///fixture.m3u8"},
		{"pseudo-protocol variant", stream + "\nsubfile,,:/fixture.m3u8"},
		{"restricted variant", stream + "\n//127.0.0.1/fixture.m3u8"},
		{"opaque audio", media + "\"skd://license.example/id\"\n" + stream + ",AUDIO=\"audio\"\nvideo.m3u8"},
		{"duplicate audio URI", media + "\"http://169.254.169.254/audio.m3u8\",URI=\"audio.m3u8\"\n" + stream + ",AUDIO=\"audio\"\nvideo.m3u8"},
		{"pseudo-protocol key", key + "\"crypto:file:/fixture.key\"\n" + stream + "\nvideo.m3u8"},
		{"restricted key", key + "\"http://192.168.1.2/fixture.key\"\n" + stream + "\nvideo.m3u8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := "#EXTM3U\n" + tc.content + "\n"
			mp, err := ParseMasterPlaylist(manifest, base)
			if err != nil || mp == nil {
				t.Fatalf("parse fixture = %+v, %v", mp, err)
			}
			chosen, _ := SelectVariant(mp, DPIMain)
			if out, err := BuildMiniMasterBounded(mp, chosen, base, 4096); out != "" || !errors.Is(err, source.ErrHLSDisallowedURI) {
				t.Fatalf("mini-master = %q, %v, want disallowed URI", out, err)
			}

			rt := round28ProbeTransport(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(manifest)),
					Request:    req,
				}, nil
			})
			res, err := ResolveHLSPreselect(t.Context(), &http.Client{Transport: rt}, entry, DPIMain, nil, "")
			if res != nil || !errors.Is(err, source.ErrHLSDisallowedURI) {
				t.Fatalf("resolution = %+v, %v, want disallowed URI", res, err)
			}
		})
	}
}

func TestWave9B1HLSMiniMasterKeepsDRMAndLocalRenditions(t *testing.T) {
	const drm = "skd://license.example/fixture"
	const manifest = "#EXTM3U\n" +
		"#EXT-X-SESSION-KEY:METHOD=SAMPLE-AES,URI=\"" + drm + "\"\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio\",NAME=\"main\",URI=\"audio.m3u8\"\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=1000,AUDIO=\"audio\"\nvideo.m3u8\n"
	base, err := url.Parse("http://127.0.0.1:8080/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	mp, err := ParseMasterPlaylist(manifest, base)
	if err != nil || mp == nil {
		t.Fatalf("parse fixture = %+v, %v", mp, err)
	}
	chosen, _ := SelectVariant(mp, DPIMain)
	body, err := BuildMiniMasterBounded(mp, chosen, base, 4096)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{drm, "http://127.0.0.1:8080/audio.m3u8", "http://127.0.0.1:8080/video.m3u8"} {
		if !strings.Contains(body, want) {
			t.Errorf("mini-master missing %q: %s", want, body)
		}
	}
}

func TestWave9B2CatchupKeepsPublicChannelsOffLocalHosts(t *testing.T) {
	start := time.Date(2026, 6, 1, 1, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	for _, tc := range []struct {
		name, base, template, want string
	}{
		{"public to metadata", "https://tv.example/live.m3u8", "http://169.254.169.254/vod.m3u8", ""},
		{"network-path loopback", "https://tv.example/live.m3u8", "//127.0.0.1:8080/vod.m3u8", ""},
		{"public to private IPv6", "https://tv.example/live.m3u8", "http://[fd00::1]/vod.m3u8", ""},
		{"public to mDNS", "https://tv.example/live.m3u8", "//nas.LoCaL./vod.m3u8", ""},
		{"public to public", "https://tv.example/live.m3u8", "//archive.example/vod.m3u8", "https://archive.example/vod.m3u8"},
		{"local to private", "http://127.0.0.1/live.m3u8", "//192.168.1.2/vod.m3u8", "http://192.168.1.2/vod.m3u8"},
		{"mDNS to private", "http://nas.local/live.m3u8", "//192.168.1.2/vod.m3u8", "http://192.168.1.2/vod.m3u8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := buildCatchupURLAt(model.Channel{model.KeyURL: tc.base}, "default", tc.template, start, end, end, false)
			if got != tc.want || ok != (tc.want != "") {
				t.Fatalf("catchup = %q, %t, want %q", got, ok, tc.want)
			}
		})
	}
}

func TestWave9B3NativeRelayScopesURLUserinfo(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		want      bool
	}{
		{"username and password", " https://user:fixture@tv.example/live.m3u8 ", true},
		{"username only", "http://user@tv.example/live.m3u8", true},
		{"at sign in path", "https://tv.example/@user/live.m3u8", false},
		{"no userinfo", "http://tv.example/live.m3u8", false},
		{"non HTTP", "rtsp://user@tv.example/live", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := needsNativeProxyRelayForOS("linux", tc.raw, "", false, nil); got != tc.want {
				t.Fatalf("NeedsNativeProxyRelay = %t, want %t", got, tc.want)
			}
		})
	}
}
