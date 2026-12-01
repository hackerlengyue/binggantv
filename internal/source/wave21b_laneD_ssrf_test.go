package source

import (
	"net/netip"
	"testing"
)

func TestMediaSpecialUseIPv4Restriction(t *testing.T) {
	for host, restricted := range map[string]bool{
		"0.0.0.0":                            true,
		"0.0.0.1":                            true,
		"0.1.2.3":                            true,
		"0.255.255.255":                      true,
		"::ffff:0.0.0.1":                     true,
		"64:ff9b::0.0.0.1":                   true,
		"2002:0000:0001::":                   true,
		"255.255.255.255":                    true,
		"::ffff:255.255.255.255":             true,
		"64:ff9b::255.255.255.255":           true,
		"1.0.0.0":                            false,
		"1.1.1.1":                            false,
		"93.184.216.34":                      false,
		"64:ff9b::1.1.1.1":                   false,
		"2606:2800:220:1:248:1893:25c8:1946": false,
	} {
		t.Run(host, func(t *testing.T) {
			if got := IsRestrictedMediaAddr(netip.MustParseAddr(host)); got != restricted {
				t.Errorf("IsRestrictedMediaAddr(%q) = %v, want %v", host, got, restricted)
			}
			if got := IsRestrictedMediaHost(host); got != restricted {
				t.Errorf("IsRestrictedMediaHost(%q) = %v, want %v", host, got, restricted)
			}
		})
	}
}
