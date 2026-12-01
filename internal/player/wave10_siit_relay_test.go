package player

import "testing"

func TestWave10SIITRelayRestrictedHosts(t *testing.T) {
	for _, host := range []string{
		"::ffff:0:127.0.0.1",
		"::ffff:0:169.254.169.254",
		"::ffff:0:10.0.0.1",
		"[::FFFF:0:a00:1%test-if]",
		"fd00:ec2::254",
		"metadata",
		"metadata.",
		"metadata.google.internal",
	} {
		if !isRelayRestrictedHost(host) {
			t.Errorf("isRelayRestrictedHost(%q) = false, want true", host)
		}
	}
	if host := "::ffff:0:8.8.8.8"; isRelayRestrictedHost(host) {
		t.Errorf("isRelayRestrictedHost(%q) = true, want false", host)
	}
}
