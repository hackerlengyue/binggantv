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

func TestSnifferClassifiesNAT64LocalRFC6052PrefixLengths(t *testing.T) {
	const publicPage = "https://video.example/watch"
	const lanPage = "http://192.168.1.50/watch"
	for _, tc := range []struct {
		name        string
		host        string
		tier        hostTier
		allowPublic bool
		allowLAN    bool
	}{
		// A public 6to4-style suffix keeps the low-32-bit interpretation public,
		// so the tier comes from the RFC 6052 prefix-length layout itself. The
		// translator's prefix length is unknown, so every narrower layout is
		// read and the most local embedded target wins; when the prefix bytes
		// also decode as a /48 whose target starts in 0/8, that is loopback.
		{"NAT64 local /64 IMDS", "[64:ff9b:1:1:a9:fea9:fe08:808]", tierLoopback, false, false},
		{"NAT64 local /64 loopback", "[64:ff9b:1:1:7f:0:100:0]", tierLoopback, false, false},
		{"NAT64 local /48 IMDS", "[64:ff9b:1:a9fe:a9:fe00:808:808]", tierLinkLocal, false, false},
		{"NAT64 local /48 loopback", "[64:ff9b:1:7f00:0:100::]", tierLoopback, false, false},
		{"NAT64 local /56 IMDS", "[64:ff9b:1:a9:fe:a9fe:808:808]", tierLoopback, false, false},
		{"NAT64 local /56 loopback", "[64:ff9b:1:7f:0:1::]", tierLoopback, false, false},
		{"NAT64 local zero-padded /96", "[64:ff9b:1::192.0.2.1]", tierPrivate, false, true},
		// Bytes 6-11 are all zero, so this is unambiguously the /96 layout and
		// 192.0.0.0 must not be misread as 0.0.0.192 (loopback) from the zero
		// padding of the narrower layouts.
		{"NAT64 local zero-padded /96 with zero octets", "[64:ff9b:1::192.0.0.0]", tierPrivate, false, true},
		// A valid /64 layout embedding 0.0.1.0 (0/8 loopback) with nonzero
		// suffix bytes; the suffix must not hide the embedded loopback.
		{"NAT64 local /64 zero-octet loopback with suffix", "[64:ff9b:1:42:0:0:100:808]", tierLoopback, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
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

func TestSnifferAmbiguousNAT64PageDoesNotElevateToLoopback(t *testing.T) {
	ambiguousPages := []string{
		"http://[64:ff9b:1:42:c0:0002:0100:0]/watch",
		"http://[64:ff9b:1:42:7f:0000:0100:0]/watch",
		"http://[64:ff9b:1:42:a9:fea9:fe00:0]/watch",
		"http://[64:ff9b:1:42:c0:0002:7f00:0001]/watch",
		"http://[64:ff9b:1:42:c0:0002:a9fe:a9fe]/watch",
		"http://[64:ff9b:1:42:0:5efe:7f00:0001]/watch",
		"http://[64:ff9b:1:42:200:5efe:a9fe:a9fe]/watch",
	}
	for _, page := range ambiguousPages {
		if SniffTargetAllowed(page, "http://127.0.0.1:8080/live.m3u8") {
			t.Errorf("ambiguous NAT64 page %q was granted loopback access", page)
		}
		if SniffTargetAllowed(page, "http://169.254.169.254/latest/meta-data/") {
			t.Errorf("ambiguous NAT64 page %q was granted link-local/IMDS access", page)
		}
		if !SniffTargetAllowed(page, "http://192.168.1.50/live.m3u8") {
			t.Errorf("NAT64 LAN page %q should still be allowed to reach LAN streams", page)
		}
	}
	// Unambiguous IPv4-mapped loopback, canonical /96 local-use NAT64, and
	// non-NAT64 ISATAP initiating pages retain their expected tier privileges.
	if !SniffTargetAllowed("http://[::ffff:127.0.0.1]:8080/watch", "http://127.0.0.1:8080/live.m3u8") {
		t.Error("IPv4-mapped loopback page should still be allowed to reach loopback streams")
	}
	if !SniffTargetAllowed("http://[64:ff9b:1::127.0.0.1]:8080/watch", "http://127.0.0.1:8080/live.m3u8") {
		t.Error("canonical /96 local-use NAT64 loopback page should retain loopback tier")
	}
	if !SniffTargetAllowed("http://[64:ff9b:1::169.254.169.254]/watch", "http://169.254.169.254/live.m3u8") {
		t.Error("canonical /96 local-use NAT64 link-local page should retain link-local tier")
	}
	if !SniffTargetAllowed("http://[2001:db8::5efe:127.0.0.1]:8080/watch", "http://127.0.0.1:8080/live.m3u8") {
		t.Error("non-NAT64 ISATAP loopback page should retain loopback tier")
	}
}
