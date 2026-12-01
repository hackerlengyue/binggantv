package source

import "testing"

func TestWave23PortalHostClassification(t *testing.T) {
	for _, tc := range []struct {
		host       string
		restricted bool
	}{
		{"2001:db8::1%x.local", false},
		{"fd00:ec2::254%x.local", true},
		{"fe80::1%x.local", true},
		{"nas.local", true},
		{"local", true},
	} {
		if got := isRestrictedPortalMediaHost(tc.host); got != tc.restricted {
			t.Errorf("isRestrictedPortalMediaHost(%q) = %v, want %v", tc.host, got, tc.restricted)
		}
	}
}

func TestWave23StalkerMediaLinksWithZonedIPv6(t *testing.T) {
	const publicPortal = "http://[2001:db8::1%25x.local]/portal.php"
	const lanPortal = "http://192.168.1.10/portal.php"
	for _, tc := range []struct {
		name, portal, host string
		allowed            bool
	}{
		{"public portal to mDNS", publicPortal, "nas.local", false},
		{"public portal to bare local", publicPortal, "local", false},
		{"public portal to LAN", publicPortal, "192.168.1.1", false},
		{"public portal to loopback", publicPortal, "127.0.0.1", false},
		{"LAN portal to mDNS", lanPortal, "nas.local", true},
		{"LAN portal to bare local", lanPortal, "local", false},
		{"LAN portal to public scoped IPv6", lanPortal, "[2001:db8::1%25x.local]", true},
		{"LAN portal to scoped IPv6 metadata", lanPortal, "[fd00:ec2::254%25x.local]", false},
		{"LAN portal to scoped link-local IPv6", lanPortal, "[fe80::1%25x.local]", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := "http://" + tc.host + "/live.ts"
			want := ""
			if tc.allowed {
				want = link
			}
			if got := resolveStalkerLink(link, tc.portal); got != want {
				t.Fatalf("resolveStalkerLink(%q, %q) = %q, want %q", link, tc.portal, got, want)
			}
		})
	}
}
