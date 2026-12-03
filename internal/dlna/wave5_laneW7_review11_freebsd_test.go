//go:build freebsd

package dlna

// Wave-5 Lane W5-7 Codex review #11 regression coverage for findings 2-3 that
// needs the FreeBSD routing socket itself, so it only runs on a FreeBSD host and
// is cross-compiled elsewhere.

import (
	"net"
	"net/netip"
	"os"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// TestWave5Review11FreeBSDPinnedLocalAddrDialsOnce is the runtime half of
// finding 1: with net.Dialer.LocalAddr already set, Control must not bind the
// source again or the kernel rejects the second bind with EINVAL.
func TestWave5Review11FreeBSDPinnedLocalAddrDialsOnce(t *testing.T) {
	device, err := net.InterfaceByName("lo0")
	if err != nil {
		t.Fatalf("resolve lo0: %v", err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen IPv4 loopback: %v", err)
	}
	defer listener.Close()

	dialer := &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}}
	bindPeerDialerToInterface(dialer, "lo0", device.Index)
	conn, err := dialer.Dial("tcp4", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial with a pinned LocalAddr: %v", err)
	}
	defer conn.Close()
	if local, ok := conn.LocalAddr().(*net.TCPAddr); !ok || !local.IP.IsLoopback() {
		t.Fatalf("dial local address = %v, want 127.0.0.1", conn.LocalAddr())
	}
}

// TestWave5Review11FreeBSDRouteRequestCarriesIdentity verifies the encoded
// RTM_GET request carries the allocating pid and the caller's sequence number.
func TestWave5Review11FreeBSDRouteRequestCarriesIdentity(t *testing.T) {
	seq := nextFreeBSDRouteRequestSeq()
	request, err := buildFreeBSDRouteRequest(netip.MustParseAddr("192.168.1.50"), seq)
	if err != nil {
		t.Fatalf("buildFreeBSDRouteRequest: %v", err)
	}
	if len(request) < unix.SizeofRtMsghdr {
		t.Fatalf("request is %d bytes, want at least %d", len(request), unix.SizeofRtMsghdr)
	}
	header := (*unix.RtMsghdr)(unsafe.Pointer(&request[0]))
	if header.Version != unix.RTM_VERSION || header.Type != unix.RTM_GET || header.Addrs != unix.RTA_DST {
		t.Fatalf("request header = version %d type %d addrs %d", header.Version, header.Type, header.Addrs)
	}
	if header.Seq != seq {
		t.Fatalf("request sequence = %d, want %d", header.Seq, seq)
	}
	if header.Pid != int32(os.Getpid()) {
		t.Fatalf("request pid = %d, want %d", header.Pid, os.Getpid())
	}
}

// TestWave5Review11FreeBSDDefaultFIBRouteLookup exercises a FIB 0 lookup on the
// live kernel routing socket. Skipping SO_SETFIB for FIB 0 would query a
// non-zero process default FIB instead.
func TestWave5Review11FreeBSDDefaultFIBRouteLookup(t *testing.T) {
	index, err := freeBSDRouteEgress(0, netip.MustParseAddr("127.0.0.1"))
	if err != nil {
		t.Fatalf("freeBSDRouteEgress(0, 127.0.0.1): %v", err)
	}
	if index <= 0 {
		t.Fatalf("route lookup returned interface index %d", index)
	}
}
