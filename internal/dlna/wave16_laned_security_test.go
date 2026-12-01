package dlna

import "testing"

func TestWave16DLNAHostCanonicalization(t *testing.T) {
	for _, host := range []string{"127。0。0。1", "localhost。", "ⓛⓞⓒⓐⓛⓗⓞⓢⓣ", "[::1%接口]"} {
		if dlnaHostAllowed(host, false) || !dlnaHostAllowed(host, true) {
			t.Errorf("loopback opt-in was not respected for %q", host)
		}
	}
	for _, host := range []string{"metadata。google。internal", "\ufffd.example", "[fd00:ec2::254%接口]"} {
		if dlnaHostAllowed(host, true) {
			t.Errorf("restricted host %q was allowed with loopback enabled", host)
		}
	}
	for _, host := range []string{"bücher。example。", "192。168。1。2", "[fd00::1%接口]"} {
		if !dlnaHostAllowed(host, false) {
			t.Errorf("ordinary DLNA host %q was restricted", host)
		}
	}
}
