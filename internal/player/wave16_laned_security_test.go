package player

import (
	"errors"
	"net/url"
	"testing"

	"binggantv/internal/source"
)

func TestWave16RelayHostCanonicalization(t *testing.T) {
	for _, host := range []string{
		"127。0。0。1", "localhost。", "ⓛⓞⓒⓐⓛⓗⓞⓢⓣ", "metadata。google。internal",
		"[::1%接口]",
	} {
		if !isRelayRestrictedHost(host) {
			t.Errorf("restricted host %q was allowed", host)
		}
	}
	if relayHostAllowed("\ufffd.example", true) {
		t.Error("relay allowed a malformed IDNA hostname")
	}
	if isRelayRestrictedHost("bücher。example。") {
		t.Error("public IDNA hostname was restricted")
	}
}

func TestWave16RelayHostTeredoEndpoints(t *testing.T) {
	for _, host := range []string{
		"[2001:0:7f00:1::39cc:9bfd]",   // Loopback server, public client.
		"[2001:0:c000:201::5601:5601]", // Public server, link-local client.
	} {
		if !isRelayRestrictedHost(host) {
			t.Errorf("Teredo host %q with a restricted endpoint was allowed", host)
		}
	}
	if isRelayRestrictedHost("[2001:0:c000:201::39cc:9bfd]") {
		t.Error("Teredo host with two public endpoints was restricted")
	}
}

func TestWave16HLSPreselectRejectsBackslash(t *testing.T) {
	base := &url.URL{Scheme: "https", Host: "media.example", Path: "/hls/master.m3u8"}
	for _, ref := range []string{`http://127.0.0.1\@media.example/live.m3u8`, `child\index.m3u8`, `skd:license\key`} {
		if got, err := resolveHLSPreselectURI(base, ref, true, true); got != "" || !errors.Is(err, source.ErrHLSDisallowedURI) {
			t.Errorf("preselect of %q = %q, %v", ref, got, err)
		}
	}
	if got, err := resolveHLSPreselectURI(base, "child/index.m3u8", false, false); err != nil || got != "https://media.example/hls/child/index.m3u8" {
		t.Errorf("ordinary relative preselect URI = %q, %v", got, err)
	}
}

func TestWave16RTSPRedirectRejectsBackslash(t *testing.T) {
	const orig = "rtsp://camera.example/live"
	for _, target := range []string{`rtsp://127.0.0.1\@media.example/live`, `stream\next`} {
		if scope := scopeRTSPRedirect(orig, target, StreamOptions{}); !scope.Refused {
			t.Errorf("redirect %q was not refused: %+v", target, scope)
		}
	}
	if scope := scopeRTSPRedirect(`rtsp://camera.example/live\main`, "/next", StreamOptions{}); !scope.Refused {
		t.Errorf("redirect from a backslash URL was not refused: %+v", scope)
	}
	if scope := scopeRTSPRedirect(orig, "/next", StreamOptions{}); scope.Refused || scope.URL != "rtsp://camera.example/next" {
		t.Errorf("ordinary relative redirect = %+v", scope)
	}
}

func TestWave16PublicHLSAuthorityRequiresHost(t *testing.T) {
	const previous = "https://media.example"
	for _, raw := range []string{"http:foo", "http:///chunk.ts", "http://:80/chunk.ts", "/chunk.ts", ""} {
		if got, err := checkPublicHLSAuthority(raw, previous); got != "" || !errors.Is(err, source.ErrHLSDisallowedURI) {
			t.Errorf("authority for %q = %q, %v", raw, got, err)
		}
	}
	for _, cache := range []string{"", previous} {
		if got, err := checkPublicHLSAuthority(previous+"/chunk.ts", cache); got != previous || err != nil {
			t.Errorf("public authority with previous %q = %q, %v", cache, got, err)
		}
	}
}
