//go:build darwin

package dlna

import (
	"net"
	"strings"
	"testing"
)

// TestReview9DarwinIPv6InterfaceBinding proves a pinned peer dial to an IPv6
// destination sets IPV6_BOUND_IF (IPPROTO_IPV6, 125) instead of the IPv4-only
// IP_BOUND_IF. Setting the IPv4 option on an AF_INET6 socket fails with EINVAL,
// which used to make every interface-scoped IPv6 dial fail closed.
func TestReview9DarwinIPv6InterfaceBinding(t *testing.T) {
	lo, err := net.InterfaceByName("lo0")
	if err != nil {
		t.Fatalf("resolve lo0: %v", err)
	}
	if lo.Index <= 0 {
		t.Fatalf("lo0 has invalid index %d", lo.Index)
	}

	t.Run("ipv6 loopback dial binds IPV6_BOUND_IF", func(t *testing.T) {
		listener, err := net.Listen("tcp6", "[::1]:0")
		if err != nil {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		defer listener.Close()

		accepted := make(chan net.Conn, 1)
		go func() {
			conn, err := listener.Accept()
			if err == nil {
				accepted <- conn
			}
		}()

		dialer := &net.Dialer{}
		bindPeerDialerToInterface(dialer, "lo0", lo.Index)
		conn, err := dialer.Dial("tcp6", listener.Addr().String())
		if err != nil {
			t.Fatalf("IPv6 dial pinned to lo0: %v", err)
		}
		defer conn.Close()
		select {
		case server := <-accepted:
			_ = server.Close()
		default:
		}

		local, ok := conn.LocalAddr().(*net.TCPAddr)
		if !ok || !local.IP.Equal(net.IPv6loopback) {
			t.Fatalf("IPv6 dial local address = %v, want ::1", conn.LocalAddr())
		}
	})

	t.Run("ipv4 loopback dial still binds IP_BOUND_IF", func(t *testing.T) {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Skipf("IPv4 loopback unavailable: %v", err)
		}
		defer listener.Close()

		dialer := &net.Dialer{}
		bindPeerDialerToInterface(dialer, "lo0", lo.Index)
		conn, err := dialer.Dial("tcp4", listener.Addr().String())
		if err != nil {
			t.Fatalf("IPv4 dial pinned to lo0: %v", err)
		}
		_ = conn.Close()
	})

	t.Run("unknown interface fails closed", func(t *testing.T) {
		dialer := &net.Dialer{}
		bindPeerDialerToInterface(dialer, "definitely-not-an-interface", 0)
		if _, err := dialer.Dial("tcp6", "[::1]:1"); err == nil || !strings.Contains(err.Error(), "resolve egress interface") {
			t.Fatalf("dial with unknown interface = %v, want resolve error", err)
		}
	})
}
