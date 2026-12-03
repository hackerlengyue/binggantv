//go:build freebsd

package dlna

import (
	"net"
	"strings"
	"testing"
)

// TestReview9FreeBSDScopedDialBindsInterfaceSource is the FreeBSD runtime
// check: a peer dial scoped to lo0 must bind the loopback interface's own local
// address instead of failing closed, and an unknown interface must still fail
// closed.
func TestReview9FreeBSDScopedDialBindsInterfaceSource(t *testing.T) {
	device, err := net.InterfaceByName("lo0")
	if err != nil {
		t.Fatalf("resolve lo0: %v", err)
	}

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen IPv4 loopback: %v", err)
	}
	defer listener.Close()

	dialer := &net.Dialer{}
	bindPeerDialerToInterface(dialer, "lo0", device.Index)
	conn, err := dialer.Dial("tcp4", listener.Addr().String())
	if err != nil {
		t.Fatalf("interface-scoped IPv4 dial on FreeBSD: %v", err)
	}
	defer conn.Close()
	local, ok := conn.LocalAddr().(*net.TCPAddr)
	if !ok || !local.IP.IsLoopback() {
		t.Fatalf("dial local address = %v, want 127.0.0.1", conn.LocalAddr())
	}

	unknown := &net.Dialer{}
	bindPeerDialerToInterface(unknown, "definitely-not-an-interface", 0)
	if _, err := unknown.Dial("tcp4", listener.Addr().String()); err == nil ||
		!strings.Contains(err.Error(), "resolve egress interface") {
		t.Fatalf("dial scoped to an unknown interface = %v, want resolve error", err)
	}
}
