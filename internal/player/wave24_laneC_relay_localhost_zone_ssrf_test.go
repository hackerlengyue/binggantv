package player

import "testing"

func TestWave24LaneCLocalhostZonePlayerClassification(t *testing.T) {
	for _, tc := range []struct {
		host       string
		restricted bool
	}{
		{"2001:db8::1%x.localhost", false},
		{"2001:db8::1%x.local", false},
		{"::1%x.localhost", true},
		{"fd00:ec2::254%x.localhost", true},
		{"fe80::1%x.localhost", true},
		{"stream.localhost", true},
		{"nas.local", true},
	} {
		t.Run(tc.host, func(t *testing.T) {
			if got := isRelayRestrictedHost(tc.host); got != tc.restricted {
				t.Errorf("isRelayRestrictedHost = %v, want %v", got, tc.restricted)
			}
			if got := isLocalCatchupHost(tc.host); got != tc.restricted {
				t.Errorf("isLocalCatchupHost = %v, want %v", got, tc.restricted)
			}
		})
	}
}

func TestWave24LaneCRelayPublicHLSOrigin(t *testing.T) {
	for _, tc := range []struct {
		url    string
		public bool
	}{
		{"http://[2001:db8::1%25x.localhost]/live.m3u8", true},
		{"http://[::1%25x.localhost]/live.m3u8", false},
	} {
		t.Run(tc.url, func(t *testing.T) {
			session := &Session{initialURL: tc.url}
			if got := session.isPublicOrigin(); got != tc.public {
				t.Errorf("isPublicOrigin = %v, want %v", got, tc.public)
			}
			client, err := buildStreamHTTPClient(StreamOptions{URL: tc.url, DisableSystemProxy: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(client.CloseIdleConnections)
			if _, guarded := client.Transport.(*relayDialTransport); guarded != tc.public {
				t.Errorf("guarded relay transport = %v, want %v", guarded, tc.public)
			}
		})
	}
}
