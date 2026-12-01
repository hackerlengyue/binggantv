package source

import (
	"fmt"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestWave19bPlaylistShareHostNormalization(t *testing.T) {
	for _, host := range []string{"share。example", "１９２。０。２。１", "３２２１２２５９８５", "bad\ufffdhost", "\u00ad", "nas\x7f01", "nas\x0001", `nas\other`} {
		if !isRemotePlaylistShareHost(host) {
			t.Errorf("playlist share host %q was allowed", host)
		}
	}
	for _, host := range []string{"", " localhost ", "nas", "mediaserver", "ｍｅｄｉａｓｅｒｖｅｒ"} {
		if isRemotePlaylistShareHost(host) {
			t.Errorf("playlist share host %q was rejected", host)
		}
	}
}

func TestWave19bXtreamRejectsMalformedMediaHosts(t *testing.T) {
	const public = "https://portal.example"
	const local = "http://portal.local:8080"
	for _, tc := range []struct {
		name, fallback, advertised, want string
	}{
		{"invalid IDNA", public, "https://bad\ufffdhost", public},
		{"invalid IDNA on both sides", "https://bad\ufffdhost:8080", "bad\ufffdhost", "https://bad\ufffdhost:8080"},
		{"backslash in path", public, "https://edge.example/media\\catalog", public},
		{"public to mDNS", public, "http://edge。local", public},
		{"same LAN host", local, "http://portal.local/new", "http://portal.local:8080/new"},
		{"public to public", public, "https://edge.example", "https://edge.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serverInfo := ojson.Parse(fmt.Sprintf(`{"url":%q}`, tc.advertised))
			if got := resolveXtreamStreamBase(tc.fallback, serverInfo); got != tc.want {
				t.Fatalf("stream base = %q, want %q", got, tc.want)
			}
		})
	}
	if !isRestrictedPortalMediaHost("") || !isRestrictedPortalMediaHost("bad\ufffdhost") {
		t.Fatal("empty or malformed host passed restricted destination check")
	}
	if !xtreamDirectSourcePivotsPortal("bad\ufffdhost", "https://bad\ufffdhost/stream") {
		t.Fatal("matching malformed hosts authorized a direct source")
	}
}

func TestWave19bStalkerChecksMediaAndOriginHosts(t *testing.T) {
	const public = "https://portal.example"
	const local = "http://192.168.1.2"
	for _, tc := range []struct {
		name, portal, link string
		allowed            bool
	}{
		{"invalid IDNA target", local, "https://bad\ufffdhost/stream", false},
		{"invalid IDNA origin", "https://bad\ufffdhost", "http://edge.local/stream", false},
		{"public to mDNS", public, "http://edge。local/stream", false},
		{"local to mDNS", local, "http://edge。local/stream", true},
		{"local to same LAN host", local, "http://192.168.1.2/stream", true},
		{"local to different LAN host", local, "http://192.168.1.3/stream", false},
		{"public to public", public, "https://edge.example/stream", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := ""
			if tc.allowed {
				want = tc.link
			}
			if got := guardStalkerAbsoluteLink(tc.link, tc.portal); got != want {
				t.Fatalf("media link = %q, want %q", got, want)
			}
		})
	}
}
