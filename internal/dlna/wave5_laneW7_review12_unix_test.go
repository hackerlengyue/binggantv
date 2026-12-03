//go:build unix

package dlna

// Wave-5 Lane W5-7 Codex review #12 regression coverage for finding 5: a
// wildcard LocalAddr with an explicit port is resolved to a concrete interface
// source before dialing, so net.Dialer performs the only bind.

import (
	"net"
	"net/netip"
	"testing"
)

// wave5Review12FreePort reserves and releases an ephemeral TCP port for use as
// a wildcard source port.
func wave5Review12FreePort(t *testing.T, network, address string) int {
	t.Helper()
	listener, err := net.Listen(network, address)
	if err != nil {
		t.Skipf("reserve a free port on %s %s: %v", network, address, err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatalf("close port reservation: %v", err)
	}
	return port
}

// TestWave5Review12WildcardLocalAddrResolution keeps the typed LocalAddr
// variants (TCP, UDP, IPAddr) concrete and preserves their port.
func TestWave5Review12WildcardLocalAddrResolution(t *testing.T) {
	lo, addrs := loopbackInterfaceForTest(t)
	source, ok := interfaceSourceAddr(addrs, netip.Addr{}, false)
	if !ok {
		t.Skip("loopback interface has no IPv4 address")
	}

	tcp := &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4zero, Port: 1234}}
	resolveWildcardDialerSource(tcp, lo, addrs)
	tcpAddr, ok := tcp.LocalAddr.(*net.TCPAddr)
	if !ok || !tcpAddr.IP.Equal(net.IP(source.AsSlice())) || tcpAddr.Port != 1234 {
		t.Fatalf("TCP LocalAddr = %v, want %s:1234", tcp.LocalAddr, source)
	}

	udp := &net.Dialer{LocalAddr: &net.UDPAddr{IP: net.IPv4zero, Port: 4321}}
	resolveWildcardDialerSource(udp, lo, addrs)
	udpAddr, ok := udp.LocalAddr.(*net.UDPAddr)
	if !ok || !udpAddr.IP.Equal(net.IP(source.AsSlice())) || udpAddr.Port != 4321 {
		t.Fatalf("UDP LocalAddr = %v, want %s:4321", udp.LocalAddr, source)
	}

	ip := &net.Dialer{LocalAddr: &net.IPAddr{IP: net.IPv4zero}}
	resolveWildcardDialerSource(ip, lo, addrs)
	ipAddr, ok := ip.LocalAddr.(*net.IPAddr)
	if !ok || !ipAddr.IP.Equal(net.IP(source.AsSlice())) {
		t.Fatalf("IPAddr LocalAddr = %v, want %s", ip.LocalAddr, source)
	}

	concrete := net.IPv4(192, 0, 2, 10)
	dialer := &net.Dialer{LocalAddr: &net.TCPAddr{IP: concrete, Port: 9}}
	resolveWildcardDialerSource(dialer, lo, addrs)
	if got := dialer.LocalAddr.(*net.TCPAddr); !got.IP.Equal(concrete) || got.Port != 9 {
		t.Fatalf("concrete LocalAddr was rewritten to %v", got)
	}
}

// TestWave5Review12WildcardLocalAddrBindsOnce covers finding 5: resolving a
// wildcard LocalAddr keeps the requested port and leaves one bind to
// net.Dialer instead of a Control bind followed by an EINVAL double bind.
func TestWave5Review12WildcardLocalAddrBindsOnce(t *testing.T) {
	lo, addrs := loopbackInterfaceForTest(t)
	if _, ok := interfaceSourceAddr(addrs, netip.MustParseAddr("127.0.0.1"), false); !ok {
		t.Skip("loopback interface has no IPv4 address")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("IPv4 loopback unavailable: %v", err)
	}
	defer listener.Close()
	port := wave5Review12FreePort(t, "tcp4", "127.0.0.1:0")

	dialer := &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4zero, Port: port}}
	bindDialerToInterfaceAddresses(dialer, lo, addrs)

	resolved, ok := dialer.LocalAddr.(*net.TCPAddr)
	if !ok || resolved.IP.IsUnspecified() {
		t.Fatalf("wildcard LocalAddr was not resolved to an interface source: %v", dialer.LocalAddr)
	}
	if resolved.Port != port {
		t.Fatalf("resolved source port = %d, want the requested %d", resolved.Port, port)
	}
	conn, err := dialer.Dial("tcp4", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial with a resolved wildcard LocalAddr failed: %v", err)
	}
	defer conn.Close()
	local, ok := conn.LocalAddr().(*net.TCPAddr)
	if !ok || !local.IP.IsLoopback() {
		t.Fatalf("dial local address = %v, want a loopback source", conn.LocalAddr())
	}
	if local.Port != port {
		t.Fatalf("dial local port = %d, want the requested %d", local.Port, port)
	}
}

// TestWave5Review12WildcardIPv6LocalAddrBindsOnce covers the IPv6 wildcard.
func TestWave5Review12WildcardIPv6LocalAddrBindsOnce(t *testing.T) {
	lo, addrs := loopbackInterfaceForTest(t)
	if _, ok := interfaceSourceAddr(addrs, netip.MustParseAddr("::1"), true); !ok {
		t.Skip("loopback interface has no IPv6 address")
	}
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	defer listener.Close()
	port := wave5Review12FreePort(t, "tcp6", "[::1]:0")

	dialer := &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv6zero, Port: port}}
	bindDialerToInterfaceAddresses(dialer, lo, addrs)

	resolved, ok := dialer.LocalAddr.(*net.TCPAddr)
	if !ok || resolved.IP.IsUnspecified() {
		t.Fatalf("wildcard IPv6 LocalAddr was not resolved to an interface source: %v", dialer.LocalAddr)
	}
	if resolved.Port != port {
		t.Fatalf("resolved source port = %d, want the requested %d", resolved.Port, port)
	}
	conn, err := dialer.Dial("tcp6", listener.Addr().String())
	if err != nil {
		t.Fatalf("IPv6 dial with a resolved wildcard LocalAddr failed: %v", err)
	}
	defer conn.Close()
	local, ok := conn.LocalAddr().(*net.TCPAddr)
	if !ok || !local.IP.IsLoopback() {
		t.Fatalf("dial local address = %v, want ::1", conn.LocalAddr())
	}
}

// TestWave5Review13PortOnlyWildcardLocalAddrBindsOnce covers Review #13 P3 #4:
// a port-only LocalAddr (&net.TCPAddr{Port: p} with empty IP) binds once for
// the dialed address family, preserving the requested port without EINVAL.
func TestWave5Review13PortOnlyWildcardLocalAddrBindsOnce(t *testing.T) {
	lo, addrs := loopbackInterfaceForTest(t)

	t.Run("ipv4", func(t *testing.T) {
		if _, ok := interfaceSourceAddr(addrs, netip.MustParseAddr("127.0.0.1"), false); !ok {
			t.Skip("loopback interface has no IPv4 address")
		}
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Skipf("IPv4 loopback unavailable: %v", err)
		}
		defer listener.Close()
		port := wave5Review12FreePort(t, "tcp4", "127.0.0.1:0")

		dialer := &net.Dialer{LocalAddr: &net.TCPAddr{Port: port}}
		bindDialerToInterfaceAddresses(dialer, lo, addrs)

		conn, err := dialer.Dial("tcp4", listener.Addr().String())
		if err != nil {
			t.Fatalf("IPv4 dial with port-only LocalAddr failed: %v", err)
		}
		defer conn.Close()
		local, ok := conn.LocalAddr().(*net.TCPAddr)
		if !ok || !local.IP.IsLoopback() || local.Port != port {
			t.Fatalf("dial local address = %v, want loopback:%d", conn.LocalAddr(), port)
		}
	})

	t.Run("ipv6", func(t *testing.T) {
		if _, ok := interfaceSourceAddr(addrs, netip.MustParseAddr("::1"), true); !ok {
			t.Skip("loopback interface has no IPv6 address")
		}
		listener, err := net.Listen("tcp6", "[::1]:0")
		if err != nil {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		defer listener.Close()
		port := wave5Review12FreePort(t, "tcp6", "[::1]:0")

		dialer := &net.Dialer{LocalAddr: &net.TCPAddr{Port: port}}
		bindDialerToInterfaceAddresses(dialer, lo, addrs)

		conn, err := dialer.Dial("tcp6", listener.Addr().String())
		if err != nil {
			t.Fatalf("IPv6 dial with port-only LocalAddr failed: %v", err)
		}
		defer conn.Close()
		local, ok := conn.LocalAddr().(*net.TCPAddr)
		if !ok || !local.IP.IsLoopback() || local.Port != port {
			t.Fatalf("dial local address = %v, want [::1]:%d", conn.LocalAddr(), port)
		}
	})
}
