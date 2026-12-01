package source

import "testing"

func TestWave24LaneCLocalhostZoneMediaClassification(t *testing.T) {
	for _, tc := range []struct {
		host       string
		loopback   bool
		restricted bool
	}{
		{"2001:db8::1%x.localhost", false, false},
		{"2001:db8::1%x.local", false, false},
		{"2001:db8::1%localhost", false, false},
		{"2001:db8::1%local", false, false},
		{"2001:db8::1%metadata.google.internal", false, false},
		{"::1%x.localhost", true, true},
		{"::ffff:127.0.0.1%x.localhost", true, true},
		{"fd00:ec2::254%x.localhost", false, true},
		{"fe80::1%x.localhost", false, true},
		{"stream.localhost", true, true},
		{"nas.local", false, true},
		{"local", false, true},
		{"metadata.google.internal", false, true},
	} {
		t.Run(tc.host, func(t *testing.T) {
			if got := isLoopbackHost(tc.host); got != tc.loopback {
				t.Errorf("isLoopbackHost = %v, want %v", got, tc.loopback)
			}
			if got := IsRestrictedMediaHost(tc.host); got != tc.restricted {
				t.Errorf("IsRestrictedMediaHost = %v, want %v", got, tc.restricted)
			}
			if got := isRestrictedPortalMediaHost(tc.host); got != tc.restricted {
				t.Errorf("isRestrictedPortalMediaHost = %v, want %v", got, tc.restricted)
			}
		})
	}
}

func TestWave24LaneCSystemProxyAppliesToPublicScopedIPv6(t *testing.T) {
	clearTestProxyEnv(t)
	const proxyURL = "http://proxy.example.test:8080"
	t.Setenv("HTTP_PROXY", proxyURL)

	for _, tc := range []struct{ endpoint, want string }{
		{"http://[2001:db8::1%25x.localhost]/portal.php", proxyURL},
		{"http://[::1%25x.localhost]/portal.php", ""},
	} {
		if got, err := EffectiveSystemProxyForURLWithError(tc.endpoint); err != nil || got != tc.want {
			t.Errorf("proxy for %s = %q, %v, want %q", tc.endpoint, got, err, tc.want)
		}
	}
}
