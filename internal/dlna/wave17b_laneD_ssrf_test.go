package dlna

import "testing"

func TestWave17BDLNARejectsMalformedHostsAndRestrictedISATAP(t *testing.T) {
	for _, host := range []string{
		`127.0.0.1\.evil.example`, "\ufffd.example",
		"2600::5efe:169.254.169.254", "2001:4860::200:5efe:127.0.0.1",
	} {
		for _, allowLoopback := range []bool{false, true} {
			if dlnaHostAllowed(host, allowLoopback) {
				t.Errorf("DLNA unexpectedly allowed %q (allowLoopback = %v)", host, allowLoopback)
			}
		}
	}
	if !dlnaHostAllowed("2001:4860::200:5efe:8.8.8.8", false) {
		t.Error("DLNA rejected ISATAP with a public IPv4 address")
	}
}
