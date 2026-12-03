//go:build unix

package dlna

import (
	"net"
	"net/netip"
	"strings"
	"syscall"
	"testing"
)

// fakeRawConn is a syscall.RawConn that runs f without touching a real socket,
// so Control-side validation can be exercised without opening one.
type fakeRawConn struct{ calls int }

func (c *fakeRawConn) Control(f func(uintptr)) error    { c.calls++; f(^uintptr(0)); return nil }
func (c *fakeRawConn) Read(f func(uintptr) bool) error  { return nil }
func (c *fakeRawConn) Write(f func(uintptr) bool) error { return nil }

var _ syscall.RawConn = (*fakeRawConn)(nil)

// TestReview9InterfaceSourceAddrSelection exercises the FreeBSD binder's
// address-selection helper directly at runtime with synthetic interface
// addresses: longest-prefix match, same-family fallback, and fail-closed when
// the interface has no address of the dialed family.
func TestReview9InterfaceSourceAddrSelection(t *testing.T) {
	addrs := []net.Addr{
		&net.IPNet{IP: net.IPv4(192, 168, 1, 10), Mask: net.CIDRMask(24, 32)},
		&net.IPNet{IP: net.IPv4(10, 0, 5, 10), Mask: net.CIDRMask(8, 32)},
		&net.IPNet{IP: net.ParseIP("2001:db8::10"), Mask: net.CIDRMask(64, 128)},
		&net.IPNet{IP: net.ParseIP("fe80::10"), Mask: net.CIDRMask(64, 128)},
	}
	for _, tc := range []struct {
		name   string
		addrs  []net.Addr
		remote string
		ipv6   bool
		want   string
		ok     bool
	}{
		{"longest IPv4 prefix wins", addrs, "10.0.5.77", false, "10.0.5.10", true},
		{"IPv4 subnet match", addrs, "192.168.1.77", false, "192.168.1.10", true},
		{"unmatched IPv4 falls back to same family", addrs, "172.16.0.1", false, "192.168.1.10", true},
		{"IPv6 subnet match", addrs, "2001:db8::99", true, "2001:db8::10", true},
		{"IPv6 link-local match", addrs, "fe80::99", true, "fe80::10", true},
		{"no IPv6 address fails closed", addrs[:2], "2001:db8::99", true, "", false},
		{"unknown remote still picks family", addrs, "", false, "192.168.1.10", true},
		{"empty interface fails closed", nil, "192.168.1.77", false, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := netip.Addr{}
			if tc.remote != "" {
				remote = netip.MustParseAddr(tc.remote)
			}
			got, ok := interfaceSourceAddr(tc.addrs, remote, tc.ipv6)
			if ok != tc.ok {
				t.Fatalf("interfaceSourceAddr ok = %v, want %v", ok, tc.ok)
			}
			if tc.ok && got.String() != tc.want {
				t.Fatalf("interfaceSourceAddr = %s, want %s", got, tc.want)
			}
		})
	}

	if !interfaceCarriesAddr(addrs, netip.MustParseAddr("10.0.5.10")) {
		t.Fatal("interfaceCarriesAddr missed an assigned address")
	}
	if interfaceCarriesAddr(addrs, netip.MustParseAddr("10.0.5.11")) {
		t.Fatal("interfaceCarriesAddr accepted an unassigned address")
	}
	if interfaceCarriesAddr(addrs, netip.Addr{}) {
		t.Fatal("interfaceCarriesAddr accepted the zero address")
	}

	for _, tc := range []struct {
		address string
		want    string
	}{
		{"192.168.1.20:554", "192.168.1.20"},
		{"[2001:db8::20]:554", "2001:db8::20"},
		{"[fe80::20%lo0]:554", "fe80::20%lo0"},
		{"not-an-address", ""},
		{"", ""},
	} {
		got := parseDialControlAddr(tc.address)
		if tc.want == "" {
			if got.IsValid() {
				t.Fatalf("parseDialControlAddr(%q) = %s, want invalid", tc.address, got)
			}
			continue
		}
		if !got.IsValid() || got.String() != tc.want {
			t.Fatalf("parseDialControlAddr(%q) = %s, want %s", tc.address, got, tc.want)
		}
	}

	if got := dialerLocalIP(&net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(192, 168, 1, 10)}}); got.String() != "192.168.1.10" {
		t.Fatalf("dialerLocalIP = %s, want 192.168.1.10", got)
	}
	if got := dialerLocalIP(&net.Dialer{}); got.IsValid() {
		t.Fatalf("dialerLocalIP(empty) = %s, want invalid", got)
	}
	if got := dialerLocalIP(&net.Dialer{LocalAddr: &net.TCPAddr{Port: 1234}}); got.IsValid() {
		t.Fatalf("dialerLocalIP(port only) = %s, want invalid", got)
	}

	if !ipv6SocketNetwork("tcp6") || !ipv6SocketNetwork("udp6") {
		t.Fatal("ipv6SocketNetwork rejected an IPv6 family")
	}
	if ipv6SocketNetwork("tcp4") || ipv6SocketNetwork("udp4") || ipv6SocketNetwork("tcp") || ipv6SocketNetwork("unix") {
		t.Fatal("ipv6SocketNetwork accepted a non-IPv6 family")
	}
}

// TestReview9BindDialerToInterfaceAddressesRuntime runs the FreeBSD binder code
// path against the live loopback interface. Binding the source to an address
// owned by the requested interface must let the dial complete, while a source
// from another interface or a missing address family must fail closed.
func TestReview9BindDialerToInterfaceAddressesRuntime(t *testing.T) {
	lo, addrs := loopbackInterfaceForTest(t)
	fake := net.Interface{Index: 1, Name: "fake0"}
	ipv4Only := []net.Addr{&net.IPNet{IP: net.IPv4(192, 168, 1, 10), Mask: net.CIDRMask(24, 32)}}

	t.Run("IPv4 dial binds an address owned by the interface", func(t *testing.T) {
		if _, ok := interfaceSourceAddr(addrs, netip.MustParseAddr("127.0.0.1"), false); !ok {
			t.Skip("loopback interface has no IPv4 address")
		}
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Skipf("IPv4 loopback unavailable: %v", err)
		}
		defer listener.Close()

		dialer := &net.Dialer{}
		bindDialerToInterfaceAddresses(dialer, lo, addrs)
		conn, err := dialer.Dial("tcp4", listener.Addr().String())
		if err != nil {
			t.Fatalf("IPv4 dial through interface source: %v", err)
		}
		defer conn.Close()
		local, ok := conn.LocalAddr().(*net.TCPAddr)
		if !ok || !local.IP.IsLoopback() {
			t.Fatalf("IPv4 dial local address = %v, want a loopback source", conn.LocalAddr())
		}
	})

	t.Run("IPv6 dial binds an address owned by the interface", func(t *testing.T) {
		if _, ok := interfaceSourceAddr(addrs, netip.MustParseAddr("::1"), true); !ok {
			t.Skip("loopback interface has no IPv6 address")
		}
		listener, err := net.Listen("tcp6", "[::1]:0")
		if err != nil {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		defer listener.Close()

		dialer := &net.Dialer{}
		bindDialerToInterfaceAddresses(dialer, lo, addrs)
		conn, err := dialer.Dial("tcp6", listener.Addr().String())
		if err != nil {
			t.Fatalf("IPv6 dial through interface source: %v", err)
		}
		defer conn.Close()
		local, ok := conn.LocalAddr().(*net.TCPAddr)
		if !ok || !local.IP.Equal(net.IPv6loopback) {
			t.Fatalf("IPv6 dial local address = %v, want ::1", conn.LocalAddr())
		}
	})

	t.Run("source outside the interface fails closed", func(t *testing.T) {
		dialer := &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(198, 51, 100, 7)}}
		bindDialerToInterfaceAddresses(dialer, fake, ipv4Only)
		err := dialer.Control("tcp4", "192.168.1.20:554", &fakeRawConn{})
		if err == nil || !strings.Contains(err.Error(), "does not belong to egress interface") {
			t.Fatalf("Control with foreign source = %v, want ownership error", err)
		}
	})

	t.Run("source inside the interface is accepted", func(t *testing.T) {
		dialer := &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(192, 168, 1, 10)}}
		bindDialerToInterfaceAddresses(dialer, fake, ipv4Only)
		if err := dialer.Control("tcp4", "192.168.1.20:554", &fakeRawConn{}); err != nil {
			t.Fatalf("Control with interface source: %v", err)
		}
	})

	t.Run("missing address family fails closed", func(t *testing.T) {
		dialer := &net.Dialer{}
		bindDialerToInterfaceAddresses(dialer, fake, ipv4Only)
		err := dialer.Control("tcp6", "[2001:db8::20]:554", &fakeRawConn{})
		if err == nil || !strings.Contains(err.Error(), "no IPv6 address") {
			t.Fatalf("Control without IPv6 address = %v, want family error", err)
		}
	})
}

// loopbackInterfaceForTest returns the host loopback interface and its
// addresses, skipping the test when the platform exposes none.
func loopbackInterfaceForTest(t *testing.T) (net.Interface, []net.Addr) {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Skipf("list interfaces: %v", err)
	}
	for _, iface := range interfaces {
		if iface.Flags&net.FlagLoopback == 0 || iface.Index <= 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil || len(addrs) == 0 {
			continue
		}
		return iface, addrs
	}
	t.Skip("no loopback interface with addresses")
	return net.Interface{}, nil
}
