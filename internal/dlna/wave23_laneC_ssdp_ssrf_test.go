package dlna

import "testing"

func TestDLNAHostAllowedAddressPolicy(t *testing.T) {
	for _, tt := range []struct {
		host            string
		withoutLoopback bool
		withLoopback    bool
	}{
		{"fd00:ec2::254%x.localhost", false, false},
		{"fe80::1%x.localhost", false, false},
		{"fe80::1%x.local", false, false},
		{"::1%x.localhost", false, true},
		{"::ffff:127.0.0.1", false, true},
		{"localhost", false, true},
		{"sub.localhost", false, true},
		{"192.168.1.5", true, true},
		{"10.0.0.5", true, true},
		{"172.16.0.5", true, true},
		{"fd12:3456:789a::1", true, true},
		{"fd12:3456:789a::1%x.localhost", true, true},
		{"2001:4860::1%x.localhost", true, true},
		{"renderer.local", true, true},
		{"8.8.8.8", true, true},
		{"169.254.169.254", false, false},
		{"100.100.100.200", false, false},
		{"255.255.255.255", false, false},
		{"0.1.2.3", false, false},
		{"::ffff:169.254.169.254", false, false},
		{"::ffff:100.100.100.200", false, false},
		{"64:ff9b::169.254.169.254", false, false},
	} {
		t.Run(tt.host, func(t *testing.T) {
			if got := dlnaHostAllowed(tt.host, false); got != tt.withoutLoopback {
				t.Errorf("dlnaHostAllowed(%q, false) = %t, want %t", tt.host, got, tt.withoutLoopback)
			}
			if got := dlnaHostAllowed(tt.host, true); got != tt.withLoopback {
				t.Errorf("dlnaHostAllowed(%q, true) = %t, want %t", tt.host, got, tt.withLoopback)
			}
		})
	}
}
