package subtitle

import (
	"errors"
	"net/netip"
	"testing"
)

func TestWave19bProviderEndpointRejectsBackslash(t *testing.T) {
	for _, endpoint := range []string{
		"https://provider.example/model\\name",
		"https://provider.example/?model=one\\two",
	} {
		if u, err := parseEndpoint(endpoint); u != nil || err == nil {
			t.Errorf("parseEndpoint(%q) = (%v, %v), want rejection", endpoint, u, err)
		}
	}
}

func TestWave19bProviderMetadataAddressPolicy(t *testing.T) {
	if _, err := parseEndpoint("http://100.100.100.200/"); !errors.Is(err, errProviderMetadataEndpoint) {
		t.Errorf("metadata endpoint error = %v, want %v", err, errProviderMetadataEndpoint)
	}
	for _, tc := range []struct{ name, ip string }{
		{"mapped", "::ffff:100.100.100.200"},
		{"compatible", "::100.100.100.200"},
		{"translated", "::ffff:0:100.100.100.200"},
		{"NAT64 well-known", "64:ff9b::100.100.100.200"},
		{"NAT64 local /48", "64:ff9b:1:6464:64:c800::"},
		{"NAT64 local /56", "64:ff9b:1:4264:64:64c8::"},
		{"NAT64 local /64", "64:ff9b:1:42:64:6464:c800:0"},
		{"NAT64 local /96", "64:ff9b:1::100.100.100.200"},
		{"6to4", "2002:6464:64c8::1"},
		{"Teredo server", "2001:0:6464:64c8:8000:63bf:abcd:1234"},
		{"Teredo client", "2001:0:4136:e378:8000:63bf:9b9b:9b37"},
		{"ISATAP", "2001:db8::200:5efe:100.100.100.200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if addr := netip.MustParseAddr(tc.ip); !isProviderMetadataAddr(addr) {
				t.Errorf("metadata address %s was allowed", addr)
			}
		})
	}
	for _, ip := range []string{"100.100.100.201", "64:ff9b::100.100.100.201", "192.168.1.2", "::1"} {
		if isProviderMetadataAddr(netip.MustParseAddr(ip)) {
			t.Errorf("permitted provider address %s was blocked", ip)
		}
	}
}

func TestProviderMetadataRejectsISATAPUnderTransitionPrefixes(t *testing.T) {
	for _, tc := range []struct{ name, ip string }{
		{"6to4 ISATAP AWS", "2002:0808:0808::5efe:169.254.169.254"},
		{"6to4 ISATAP Alibaba", "2002:0808:0808::5efe:100.100.100.200"},
		{"Teredo ISATAP AWS", "2001:0:808:808:0:5efe:169.254.169.254"},
		{"Teredo ISATAP Alibaba", "2001:0:808:808:0:5efe:100.100.100.200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if addr := netip.MustParseAddr(tc.ip); !isProviderMetadataAddr(addr) {
				t.Errorf("metadata address %s was allowed", addr)
			}
		})
	}
	for _, ip := range []string{"2002:808:808::5efe:8.8.8.8", "2001:0:808:808:0:5efe:8.8.8.8"} {
		if isProviderMetadataAddr(netip.MustParseAddr(ip)) {
			t.Errorf("permitted transition address %s was blocked", ip)
		}
	}
}
