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

func TestDLNAHostAllowedRejectsULAISATAPRestrictedIPv4(t *testing.T) {
	for _, host := range []string{
		"fd00::5efe:169.254.169.254",
		"fd00::200:5efe:127.0.0.1",
		"fc00::5efe:100.100.100.200",
		"fd12:3456:789a::5efe:0.0.0.1",
	} {
		for _, allowLoopback := range []bool{false, true} {
			if dlnaHostAllowed(host, allowLoopback) {
				t.Errorf("DLNA allowed ULA ISATAP %q (allowLoopback = %v)", host, allowLoopback)
			}
		}
		if remoteMediaURIAllowed(t.Context(), "http://["+host+"]:8080/media") {
			t.Errorf("remote media URI allowed ULA ISATAP %q", host)
		}
	}
	for _, host := range []string{
		"fd12:3456:789a::1",
		"fd00::5efe:8.8.8.8",
	} {
		if !dlnaHostAllowed(host, false) {
			t.Errorf("DLNA rejected private address %q", host)
		}
		if !remoteMediaURIAllowed(t.Context(), "http://["+host+"]:8080/media") {
			t.Errorf("remote media URI rejected private address %q", host)
		}
	}
	if dlnaHostAllowed("fe80::5efe:8.8.8.8", false) || dlnaHostAllowed("fe80::5efe:8.8.8.8", true) {
		t.Error("DLNA allowed a link-local ISATAP host")
	}
}
