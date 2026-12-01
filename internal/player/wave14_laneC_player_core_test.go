package player

import (
	"maps"
	"net/http"
	"net/url"
	"testing"
)

func TestWave14C5CookieIPDomainRequiresExactMatch(t *testing.T) {
	for _, tc := range []struct {
		name, rawURL, domain string
		want                 bool
	}{
		{"IPv4 suffix", "https://10.1.2.3/live", ".1.2.3", false},
		{"IP domain on DNS host", "https://example.10.1.2.3/live", ".10.1.2.3", false},
		{"IPv4 exact", "https://10.1.2.3/live", ".10.1.2.3", true},
		{"IPv6 mapped suffix", "https://[::ffff:10.1.2.3]/live", "1.2.3", false},
		{"IPv6 bracketed exact", "https://[2001:db8::1]/live", "[2001:DB8::1]", true},
		{"IPv6 zoned exact", "https://[fe80::1%25en0]/live", "fe80::1", true},
		{"IPv6 mismatch", "https://[fe80::1%25en0]/live", "[fe80::2]", false},
		{"DNS suffix", "https://cdn.example.test/live", ".example.test", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jar := newOriginScopedCookieJar()
			u, err := url.Parse(tc.rawURL)
			if err != nil {
				t.Fatal(err)
			}
			jar.SetCookies(u, []*http.Cookie{{Name: "session", Value: "value", Domain: tc.domain}})
			if got := len(jar.Cookies(u)) != 0; got != tc.want {
				t.Errorf("stored cookie for host %q and domain %q = %t, want %t", u.Hostname(), tc.domain, got, tc.want)
			}
		})
	}
}

func TestWave14C5RejectsCookiePathControls(t *testing.T) {
	jar := newOriginScopedCookieJar()
	u, err := url.Parse("https://example.test/live/index.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	jar.SetCookies(u, []*http.Cookie{{Name: "session", Value: "ok", Path: "/live"}})
	for _, path := range []string{"\t/live", "/live\r", "/li\x00ve", "/li\x01ve", "/li\x7fve"} {
		jar.SetCookies(u, []*http.Cookie{{Name: "session", Value: "rejected", Path: path}})
	}
	stored := jar.origins[canonicalOrigin(u.String())]
	if len(stored) != 1 || stored[0].value != "ok" || stored[0].path != "/live" {
		t.Errorf("unexpected stored cookies: %+v", stored)
	}
}

func TestWave14C6NativeHeadersStripConnectionNominationsAndDedup(t *testing.T) {
	headers := map[string]string{
		"Connection": " keep-alive, x-Hop\t,, X-OTHER ",
		"cONNECTION": "X-Third",
		"X-Hop":      "first hop",
		"x-other":    "second hop",
		"X-THIRD":    "third hop",
		"Keep-Alive": "owned by HTTP stack",
		"X-Token":    "first valid spelling",
		"x-token":    "second valid spelling",
		"X-Fallback": "invalid\x00value",
		"x-fallback": "valid value",
		"User-Agent": " agent ",
	}
	want := map[string]string{"X-Token": "first valid spelling", "x-fallback": "valid value", "User-Agent": "agent"}
	for range 32 {
		if got := PlanNativeOpenRequest(NativeOpenConfig{Headers: headers}).Headers; !maps.Equal(got, want) {
			t.Fatalf("native request headers = %v, want %v", got, want)
		}
	}
}

func TestWave14C7WindowsRegistryCandidateValidation(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{`C:\Program Files\VideoLAN\VLC\vlc.EXE`, true},
		{`d:/Players/mpv.exe`, true},
		{`\\server\share\vlc.exe`, false},
		{`\\?\C:\Tools\vlc.exe`, false},
		{`C:vlc.exe`, false},
		{`tools\vlc.exe`, false},
		{`C:\Tools/../VLC\vlc.exe`, false},
		{`C:\Tools\vlc.cmd`, false},
	} {
		if got := isAbsoluteWindowsEXE(tc.path); got != tc.want {
			t.Errorf("isAbsoluteWindowsEXE(%q) = %t, want %t", tc.path, got, tc.want)
		}
	}
}
