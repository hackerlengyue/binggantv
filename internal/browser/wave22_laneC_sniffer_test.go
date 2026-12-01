package browser

import (
	"net/url"
	"testing"
)

func TestWave22SnifferPublicIPv6ZoneDoesNotInheritLoopbackTrust(t *testing.T) {
	const page = "http://[2001:db8::1%25x.localhost]/"
	parsed, err := url.Parse(page)
	if err != nil {
		t.Fatal(err)
	}
	if tier, ok := hostTierOf(parsed); !ok || tier != tierPublic {
		t.Errorf("hostTierOf(%q) = %v, %v, want tierPublic, true", page, tier, ok)
	}
	for _, host := range []string{"127.0.0.1", "169.254.169.254", "192.168.1.1"} {
		target := "http://" + host + "/live.m3u8"
		if SniffTargetAllowed(page, target) {
			t.Errorf("public IPv6 page was allowed to capture %q", target)
		}
	}
}

func TestWave22SnifferRestrictsLocalTargets(t *testing.T) {
	const publicPage = "https://video.example/watch"
	const lanPage = "http://192.168.1.5/"
	for _, tc := range []struct {
		host     string
		wantTier hostTier
		allowLAN bool
	}{
		{"[::1%25x.local]:8080", tierLoopback, false},
		{"[fe80::1%25x.local]", tierLinkLocal, false},
		{"[fd00:ec2::254%25x.local]", tierLinkLocal, false},
		{"local", tierPrivate, true},
		{"100.100.100.200", tierLinkLocal, false},
		{"[::ffff:100.100.100.200]", tierLinkLocal, false},
		{"[64:ff9b::6464:64c8]", tierLinkLocal, false},
		{"[2002:6464:64c8::]", tierLinkLocal, false},
		{"255.255.255.255", tierLinkLocal, false},
		{"[::ffff:255.255.255.255]", tierLinkLocal, false},
		{"[64:ff9b::255.255.255.255]", tierLinkLocal, false},
	} {
		t.Run(tc.host, func(t *testing.T) {
			target := "http://" + tc.host + "/live.m3u8"
			parsed, err := url.Parse(target)
			if err != nil {
				t.Fatal(err)
			}
			if tier, ok := hostTierOf(parsed); !ok || tier != tc.wantTier {
				t.Errorf("hostTierOf(%q) = %v, %v, want %v, true", target, tier, ok, tc.wantTier)
			}
			if SniffTargetAllowed(publicPage, target) {
				t.Errorf("public page was allowed to capture %q", target)
			}
			if got := SniffTargetAllowed(lanPage, target); got != tc.allowLAN {
				t.Errorf("LAN page capture of %q = %v, want %v", target, got, tc.allowLAN)
			}
		})
	}
}

func TestWave22SnifferRejectsMalformedIPv6Literal(t *testing.T) {
	const target = "http://[2001:db8::xyz%25x.localhost]/live.m3u8"
	parsed := &url.URL{Host: "[2001:db8::xyz%x.localhost]"}
	if _, ok := hostTierOf(parsed); ok {
		t.Errorf("hostTierOf accepted malformed IPv6 literal %q", target)
	}
	if SniffTargetAllowed("http://localhost/", target) {
		t.Errorf("loopback page was allowed to capture malformed target %q", target)
	}
}
