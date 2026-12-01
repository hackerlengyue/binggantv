package dlna

import (
	"testing"

	"binggantv/internal/source"
)

func TestDLNAHostAllowedKeepsMDNSRenderers(t *testing.T) {
	for _, host := range []string{"local", "tv.local", "tv。LOCAL."} {
		if !source.IsRestrictedMediaHost(host) || !dlnaHostAllowed(host, false) {
			t.Errorf("mDNS host %q should be restricted for public media and allowed for DLNA", host)
		}
	}
	for _, host := range []string{"tv.localhost", "::1%network.local", "fd00:ec2::254%network.local"} {
		if dlnaHostAllowed(host, false) {
			t.Errorf("restricted DLNA destination %q should still be rejected", host)
		}
	}
}
