package browser

import (
	"net/url"
	"strings"
	"testing"
)

func TestWave19bSnifferRejectsInvalidHosts(t *testing.T) {
	const page = "https://video.example/watch"
	for _, tc := range []struct {
		name string
		host string
	}{
		{"malformed punycode", "xn--a.example"},
		{"empty after IDNA mapping", "\u200b"},
		{"DNS label too long", strings.Repeat("a", 64) + ".example"},
		{"DNS name too long", strings.Repeat(strings.Repeat("a", 63)+".", 4) + "a"},
		{"backslash", "cdn\\.example"},
		{"whitespace", "cdn\u00a0.example"},
		{"control", "cdn\x01.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if host, ok := canonicalHost(tc.host); ok || host != "" {
				t.Errorf("canonicalHost(%q) = %q, %v, want empty and false", tc.host, host, ok)
			}
			target := "http://" + tc.host + "/live.m3u8"
			if SniffTargetAllowed(page, target) {
				t.Errorf("invalid stream host %q was allowed", tc.host)
			}
		})
	}
	if !SniffTargetAllowed(page, "https://bücher.example/live.m3u8") {
		t.Error("valid IDNA stream host was blocked")
	}
}

func TestWave19bSnifferRespectsHostTiers(t *testing.T) {
	const publicPage = "https://video.example/watch"
	const lanPage = "http://192.168.1.50/watch"
	for _, tc := range []struct {
		host        string
		tier        hostTier
		allowPublic bool
		allowLAN    bool
	}{
		{"[2001:db8::5efe:127.0.0.1]", tierLoopback, false, false},
		{"[2001:db8::200:5efe:169.254.169.254]", tierLinkLocal, false, false},
		{"[2001:db8::5efe:192.0.2.1]", tierPublic, true, true},
		{"[64:ff9b:1::127.0.0.1]", tierLoopback, false, false},
		{"[64:ff9b:1::169.254.169.254]", tierLinkLocal, false, false},
		{"[64:ff9b:1::192.0.2.1]", tierPrivate, false, true},
		{"nas.local", tierPrivate, false, true},
		{"nas。local", tierPrivate, false, true},
		{"NAS.LOCAL.", tierPrivate, false, true},
		{"local", tierPrivate, false, true},
		{"0.1.2.3", tierLoopback, false, false},
		{"127.0.0.1\u200b", tierLoopback, false, false},
		{"100.100.100.200", tierLinkLocal, false, false},
	} {
		t.Run(tc.host, func(t *testing.T) {
			if tier, ok := hostTierOf(&url.URL{Host: tc.host}); !ok || tier != tc.tier {
				t.Errorf("hostTierOf(%q) = %v, %v, want %v, true", tc.host, tier, ok, tc.tier)
			}
			target := "http://" + tc.host + "/live.m3u8"
			if got := SniffTargetAllowed(publicPage, target); got != tc.allowPublic {
				t.Errorf("public page capture = %v, want %v", got, tc.allowPublic)
			}
			if got := SniffTargetAllowed(lanPage, target); got != tc.allowLAN {
				t.Errorf("LAN page capture = %v, want %v", got, tc.allowLAN)
			}
		})
	}
}
