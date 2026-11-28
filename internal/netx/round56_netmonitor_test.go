package netx

import (
	"net"
	"net/netip"
	"testing"
)

// Standard flag combinations used by the Round 56 LAN selection tests.
const (
	round56FlagsUp      = net.FlagUp | net.FlagRunning
	round56FlagsUpMulti = net.FlagUp | net.FlagRunning | net.FlagMulticast
	round56FlagsUpP2P   = net.FlagUp | net.FlagRunning | net.FlagPointToPoint | net.FlagMulticast
)

func round56Candidate(t *testing.T, iface string, flags net.Flags, raw string) lanCandidate {
	t.Helper()
	ip := net.ParseIP(raw)
	if ip == nil {
		t.Fatalf("parse candidate address %q", raw)
	}
	return lanCandidate{Interface: iface, Flags: flags, Addr: ip}
}

// A VPN tunnel, a container bridge, a VM bridge and a physical adapter are all
// present: only the physical LAN address may be advertised to TVs.
func TestRound56SelectLocalLANIPv4PrefersPhysicalLAN(t *testing.T) {
	candidates := []lanCandidate{
		round56Candidate(t, "lo0", net.FlagUp|net.FlagLoopback, "127.0.0.1"),
		round56Candidate(t, "utun3", round56FlagsUpP2P, "10.8.0.2"),
		round56Candidate(t, "awdl0", round56FlagsUpMulti, "169.254.44.12"),
		round56Candidate(t, "llw0", round56FlagsUpMulti, "169.254.90.3"),
		round56Candidate(t, "docker0", round56FlagsUpMulti, "172.17.0.1"),
		round56Candidate(t, "bridge0", round56FlagsUpMulti, "192.168.64.1"),
		round56Candidate(t, "en0", round56FlagsUpMulti, "192.168.1.23"),
	}
	if got := selectLocalLANIPv4(candidates); got != "192.168.1.23" {
		t.Fatalf("selectLocalLANIPv4(...) = %q, want the physical LAN address 192.168.1.23", got)
	}
}

// With only point-to-point (VPN) interfaces available nothing is reachable
// from the LAN, even though those tunnels hold RFC 1918 addresses.
func TestRound56SelectLocalLANIPv4SkipsPointToPointOnly(t *testing.T) {
	candidates := []lanCandidate{
		round56Candidate(t, "utun4", round56FlagsUpP2P, "10.8.0.2"),
		round56Candidate(t, "wg0", round56FlagsUpP2P, "10.9.0.2"),
		round56Candidate(t, "tailscale0", round56FlagsUpP2P, "100.100.1.2"),
		round56Candidate(t, "en7", round56FlagsUpP2P, "192.168.50.2"),
	}
	if got := selectLocalLANIPv4(candidates); got != "127.0.0.1" {
		t.Fatalf("selectLocalLANIPv4(...) = %q, want the 127.0.0.1 fallback for VPN-only hosts", got)
	}
}

func TestRound56SelectLocalLANIPv4FallbackOrder(t *testing.T) {
	for _, tc := range []struct {
		name       string
		candidates []lanCandidate
		want       string
	}{
		{
			name: "non-virtual private beats virtual private",
			candidates: []lanCandidate{
				round56Candidate(t, "bridge0", round56FlagsUpMulti, "192.168.64.1"),
				round56Candidate(t, "fw0", round56FlagsUpMulti, "10.1.2.3"),
			},
			want: "10.1.2.3",
		},
		{
			name: "multicast primary beats non-multicast primary",
			candidates: []lanCandidate{
				round56Candidate(t, "en0", round56FlagsUp, "192.168.1.5"),
				round56Candidate(t, "eth0", round56FlagsUpMulti, "10.0.0.5"),
			},
			want: "10.0.0.5",
		},
		{
			name: "virtual private used when no primary LAN exists",
			candidates: []lanCandidate{
				round56Candidate(t, "docker0", round56FlagsUpMulti, "172.17.0.1"),
			},
			want: "172.17.0.1",
		},
		{
			name: "private bridge beats public physical address",
			candidates: []lanCandidate{
				round56Candidate(t, "en5", round56FlagsUpMulti, "203.0.113.9"),
				round56Candidate(t, "bridge0", round56FlagsUpMulti, "192.168.64.1"),
			},
			want: "192.168.64.1",
		},
		{
			name: "public non-virtual beats public virtual",
			candidates: []lanCandidate{
				round56Candidate(t, "bridge9", round56FlagsUpMulti, "198.51.100.7"),
				round56Candidate(t, "en5", round56FlagsUp, "203.0.113.9"),
			},
			want: "203.0.113.9",
		},
		{
			name: "public physical address returned when no private address qualifies",
			candidates: []lanCandidate{
				round56Candidate(t, "en0", round56FlagsUpMulti, "203.0.113.9"),
			},
			want: "203.0.113.9",
		},
		{
			name: "public virtual address is the last resort",
			candidates: []lanCandidate{
				round56Candidate(t, "vmnet8", round56FlagsUpMulti, "198.51.100.7"),
			},
			want: "198.51.100.7",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := selectLocalLANIPv4(tc.candidates); got != tc.want {
				t.Fatalf("selectLocalLANIPv4(...) = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRound56SelectLocalLANIPv4RejectsInvalidCandidates(t *testing.T) {
	for _, tc := range []struct {
		name      string
		candidate lanCandidate
	}{
		{
			name:      "down interface",
			candidate: lanCandidate{Interface: "en0", Flags: net.FlagMulticast, Addr: net.ParseIP("192.168.1.5")},
		},
		{
			name:      "loopback interface flag",
			candidate: lanCandidate{Interface: "lo0", Flags: net.FlagUp | net.FlagLoopback, Addr: net.ParseIP("192.168.1.5")},
		},
		{
			name:      "point-to-point tunnel",
			candidate: lanCandidate{Interface: "utun3", Flags: round56FlagsUpP2P, Addr: net.ParseIP("10.8.0.2")},
		},
		{
			name:      "point-to-point physical name",
			candidate: lanCandidate{Interface: "en7", Flags: round56FlagsUpP2P, Addr: net.ParseIP("192.168.50.2")},
		},
		{
			name:      "ipv6 unicast",
			candidate: lanCandidate{Interface: "en0", Flags: round56FlagsUpMulti, Addr: net.ParseIP("2001:db8::5")},
		},
		{
			name:      "ipv6 link-local",
			candidate: lanCandidate{Interface: "en0", Flags: round56FlagsUpMulti, Addr: net.ParseIP("fe80::1")},
		},
		{
			name:      "ipv4 loopback address",
			candidate: lanCandidate{Interface: "en0", Flags: round56FlagsUpMulti, Addr: net.ParseIP("127.0.0.1")},
		},
		{
			name:      "ipv4 link-local address",
			candidate: lanCandidate{Interface: "en0", Flags: round56FlagsUpMulti, Addr: net.ParseIP("169.254.10.20")},
		},
		{
			name:      "ipv4 multicast address",
			candidate: lanCandidate{Interface: "en0", Flags: round56FlagsUpMulti, Addr: net.ParseIP("224.0.0.251")},
		},
		{
			name:      "unspecified address",
			candidate: lanCandidate{Interface: "en0", Flags: round56FlagsUpMulti, Addr: net.ParseIP("0.0.0.0")},
		},
		{
			name:      "broadcast address",
			candidate: lanCandidate{Interface: "en0", Flags: round56FlagsUpMulti, Addr: net.ParseIP("255.255.255.255")},
		},
		{
			name:      "nil address",
			candidate: lanCandidate{Interface: "en0", Flags: round56FlagsUpMulti, Addr: nil},
		},
		{
			name:      "empty address",
			candidate: lanCandidate{Interface: "en0", Flags: round56FlagsUpMulti, Addr: net.IP{}},
		},
		{
			name:      "malformed address",
			candidate: lanCandidate{Interface: "en0", Flags: round56FlagsUpMulti, Addr: net.IP{192, 168, 1}},
		},
		{
			name:      "mapped ipv4 loopback",
			candidate: lanCandidate{Interface: "en0", Flags: round56FlagsUpMulti, Addr: net.ParseIP("::ffff:127.0.0.1")},
		},
		{
			name:      "mapped ipv4 link-local",
			candidate: lanCandidate{Interface: "en0", Flags: round56FlagsUpMulti, Addr: net.ParseIP("::ffff:169.254.1.1")},
		},
		{
			name:      "mapped ipv4 multicast",
			candidate: lanCandidate{Interface: "en0", Flags: round56FlagsUpMulti, Addr: net.ParseIP("::ffff:224.0.0.1")},
		},
		{
			name:      "mapped unspecified",
			candidate: lanCandidate{Interface: "en0", Flags: round56FlagsUpMulti, Addr: net.ParseIP("::ffff:0.0.0.0")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := selectLocalLANIPv4([]lanCandidate{tc.candidate}); got != "127.0.0.1" {
				t.Fatalf("selectLocalLANIPv4(%+v) = %q, want the 127.0.0.1 fallback", tc.candidate, got)
			}
		})
	}
}

// IPv4-mapped IPv6 must come back as a plain dotted quad, while mapped forms
// of invalid addresses above are rejected after unmapping.
func TestRound56SelectLocalLANIPv4UnmapsIPv4MappedAddress(t *testing.T) {
	mapped := net.ParseIP("::ffff:192.168.1.77")
	if len(mapped) != net.IPv6len || mapped.To4() == nil {
		t.Fatalf("test setup: %v is not an IPv4-mapped IPv6 address", mapped)
	}
	if got := selectLocalLANIPv4([]lanCandidate{
		{Interface: "en0", Flags: round56FlagsUpMulti, Addr: mapped},
	}); got != "192.168.1.77" {
		t.Fatalf("selectLocalLANIPv4(mapped) = %q, want %q", got, "192.168.1.77")
	}

	fourByte := net.IP{192, 168, 1, 5}
	if got := selectLocalLANIPv4([]lanCandidate{
		{Interface: "en0", Flags: round56FlagsUpMulti, Addr: fourByte},
	}); got != "192.168.1.5" {
		t.Fatalf("selectLocalLANIPv4(four-byte IP) = %q, want %q", got, "192.168.1.5")
	}
}

// Equal ranks keep the operating system interface order, so repeated calls on
// the same interface list always advertise the same address.
func TestRound56SelectLocalLANIPv4KeepsInterfaceOrderWithinRank(t *testing.T) {
	first := round56Candidate(t, "en0", round56FlagsUpMulti, "192.168.1.10")
	second := round56Candidate(t, "en1", round56FlagsUpMulti, "10.0.0.2")
	if got := selectLocalLANIPv4([]lanCandidate{first, second}); got != "192.168.1.10" {
		t.Fatalf("selectLocalLANIPv4([en0 en1]) = %q, want the first interface address 192.168.1.10", got)
	}
	if got := selectLocalLANIPv4([]lanCandidate{second, first}); got != "10.0.0.2" {
		t.Fatalf("selectLocalLANIPv4([en1 en0]) = %q, want the first interface address 10.0.0.2", got)
	}
}

func TestRound56SelectLocalLANIPv4EmptyCandidates(t *testing.T) {
	if got := selectLocalLANIPv4(nil); got != "127.0.0.1" {
		t.Fatalf("selectLocalLANIPv4(nil) = %q, want 127.0.0.1", got)
	}
	if got := selectLocalLANIPv4([]lanCandidate{}); got != "127.0.0.1" {
		t.Fatalf("selectLocalLANIPv4(empty) = %q, want 127.0.0.1", got)
	}
}

func TestRound56LANInterfaceClassification(t *testing.T) {
	for _, tc := range []struct {
		name    string
		primary bool
		virtual bool
	}{
		{"en0", true, false},
		{"enp3s0", true, false},
		{"ens33", true, false},
		{"eth0", true, false},
		{"Ethernet", true, false},
		{"ETH0", true, false},
		{"wlan0", true, false},
		{"wlp2s0", true, false},
		{"Wi-Fi", true, false},
		{"bridge0", false, true},
		{"docker0", false, true},
		{"vmnet1", false, true},
		{"vmnet8", false, true},
		{"vboxnet0", false, true},
		{"utun3", false, true},
		{"UTUN3", false, true},
		{"tun0", false, true},
		{"tap0", false, true},
		{"wg0", false, true},
		{"tailscale0", false, true},
		{"veth1a2b3c", false, true},
		{"virbr0", false, true},
		{"awdl0", false, true},
		{"llw0", false, true},
		{"vEthernet (WSL)", false, true},
		{"gif0", false, false},
		{"ppp0", false, false},
		{"ap1", false, false},
		{"stf0", false, false},
		{"", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasAnyPrefix(tc.name, primaryLANPrefixes); got != tc.primary {
				t.Errorf("hasAnyPrefix(%q, primaryLANPrefixes) = %t, want %t", tc.name, got, tc.primary)
			}
			if got := hasAnyPrefix(tc.name, virtualLANPrefixes); got != tc.virtual {
				t.Errorf("hasAnyPrefix(%q, virtualLANPrefixes) = %t, want %t", tc.name, got, tc.virtual)
			}
		})
	}
}

// Smoke test for the real entry point: whenever it returns something other
// than the loopback fallback it must be a usable unicast IPv4 literal.
func TestRound56LocalLANIPv4ReturnsUsableAddress(t *testing.T) {
	got := LocalLANIPv4()
	addr, err := netip.ParseAddr(got)
	if err != nil || !addr.Is4() {
		t.Fatalf("LocalLANIPv4() = %q, want a parseable IPv4 literal", got)
	}
	if addr.IsUnspecified() || addr.IsMulticast() || addr.IsLinkLocalUnicast() {
		t.Fatalf("LocalLANIPv4() = %q, want a unicast IPv4 address", got)
	}
}
