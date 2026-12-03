//go:build unix

package dlna

import (
	"errors"
	"net"
	"net/netip"
	"strings"
	"syscall"
	"testing"
)

// review10RawConn is a syscall.RawConn whose Control callback runs against a
// fixed descriptor, so the FreeBSD egress policy can be exercised natively.
type review10RawConn struct {
	controlCalled bool
	descriptor    uintptr
}

func (c *review10RawConn) Control(f func(fd uintptr)) error {
	c.controlCalled = true
	f(c.descriptor)
	return nil
}

func (c *review10RawConn) Read(func(fd uintptr) bool) error  { return nil }
func (c *review10RawConn) Write(func(fd uintptr) bool) error { return nil }

// TestReview10FreeBSDEgressFIBSelection covers finding 2's FIB policy: the FIB
// whose route leaves through the requested interface is selected, and no
// matching FIB (or no usable route lookup) fails closed.
func TestReview10FreeBSDEgressFIBSelection(t *testing.T) {
	const ifaceIndex = 3
	dst := netip.MustParseAddr("192.168.1.50")

	t.Run("selects the FIB that routes out the interface", func(t *testing.T) {
		egressByFIB := map[int]int{0: 9, 1: 4, 2: ifaceIndex, 3: 7}
		fib, err := freeBSDEgressFIB(ifaceIndex, dst, 4, func(fib int, _ netip.Addr) (int, error) {
			return egressByFIB[fib], nil
		})
		if err != nil || fib != 2 {
			t.Fatalf("freeBSDEgressFIB = (%d, %v), want (2, nil)", fib, err)
		}
	})

	t.Run("single routing table matching the interface is enough", func(t *testing.T) {
		fib, err := freeBSDEgressFIB(ifaceIndex, dst, 1, func(int, netip.Addr) (int, error) {
			return ifaceIndex, nil
		})
		if err != nil || fib != 0 {
			t.Fatalf("freeBSDEgressFIB = (%d, %v), want (0, nil)", fib, err)
		}
	})

	t.Run("more-specific route out another NIC fails closed", func(t *testing.T) {
		_, err := freeBSDEgressFIB(ifaceIndex, dst, 4, func(int, netip.Addr) (int, error) {
			return 9, nil
		})
		if err == nil || !strings.Contains(err.Error(), "no routing table routes") {
			t.Fatalf("freeBSDEgressFIB error = %v, want a fail-closed no-route error", err)
		}
	})

	t.Run("unusable route lookups fail closed", func(t *testing.T) {
		lookupErr := errors.New("routing socket unavailable")
		_, err := freeBSDEgressFIB(ifaceIndex, dst, 2, func(int, netip.Addr) (int, error) {
			return 0, lookupErr
		})
		if err == nil || !strings.Contains(err.Error(), "route lookup failed") || !errors.Is(err, lookupErr) {
			t.Fatalf("freeBSDEgressFIB error = %v, want the lookup failure surfaced", err)
		}
	})

	t.Run("no routing tables fails closed", func(t *testing.T) {
		if _, err := freeBSDEgressFIB(ifaceIndex, dst, 0, func(int, netip.Addr) (int, error) {
			t.Fatal("route lookup ran without a routing table")
			return 0, nil
		}); err == nil {
			t.Fatal("freeBSDEgressFIB accepted zero routing tables")
		}
	})
}

// TestReview10FreeBSDScopedDialControl covers finding 2's dial path: when a FIB
// routes the destination out the requested interface, SO_SETFIB runs before the
// source bind; when no FIB does, the dial fails closed before touching the
// socket (and therefore before any SYN).
func TestReview10FreeBSDScopedDialControl(t *testing.T) {
	device := net.Interface{Index: 3, Name: "lan0"}
	addrs := []net.Addr{
		&net.IPNet{IP: net.IPv4(192, 168, 1, 10), Mask: net.CIDRMask(24, 32)},
	}
	dst := "192.168.1.50:49152"

	t.Run("enforcing FIB selects SO_SETFIB then binds source", func(t *testing.T) {
		var (
			gotFIB     int
			gotSource  netip.Addr
			gotIfIndex int
			order      []string
		)
		control := freeBSDDialControl(device, addrs, netip.Addr{}, 2,
			func(fib int, _ netip.Addr) (int, error) {
				if fib == 1 {
					return device.Index, nil
				}
				return 9, nil
			},
			func(_ int, fib int) error {
				order = append(order, "setfib")
				gotFIB = fib
				return nil
			},
			func(_ int, source netip.Addr, ifIndex int) error {
				order = append(order, "bind")
				gotSource, gotIfIndex = source, ifIndex
				return nil
			})
		raw := &review10RawConn{descriptor: 7}
		if err := control("tcp4", dst, raw); err != nil {
			t.Fatalf("control = %v, want nil", err)
		}
		if !raw.controlCalled {
			t.Fatal("control never touched the socket")
		}
		if gotFIB != 1 {
			t.Fatalf("selected FIB = %d, want the FIB that routes out lan0", gotFIB)
		}
		if gotSource != netip.MustParseAddr("192.168.1.10") || gotIfIndex != device.Index {
			t.Fatalf("bound source = %s on index %d, want 192.168.1.10 on %d", gotSource, gotIfIndex, device.Index)
		}
		if len(order) != 2 || order[0] != "setfib" || order[1] != "bind" {
			t.Fatalf("socket option order = %v, want setfib before bind", order)
		}
	})

	t.Run("no enforcing FIB fails closed before the socket is touched", func(t *testing.T) {
		setFIB := func(int, int) error {
			t.Fatal("SO_SETFIB ran although no FIB routes out the interface")
			return nil
		}
		bind := func(int, netip.Addr, int) error {
			t.Fatal("bind ran although no FIB routes out the interface")
			return nil
		}
		control := freeBSDDialControl(device, addrs, netip.Addr{}, 2,
			func(int, netip.Addr) (int, error) { return 9, nil },
			setFIB, bind)
		raw := &review10RawConn{descriptor: 7}
		if err := control("tcp4", dst, raw); err == nil {
			t.Fatal("control accepted a dial no FIB routes out lan0")
		}
		if raw.controlCalled {
			t.Fatal("control touched the socket before proving the egress interface")
		}
	})

	t.Run("pinned source must belong to the interface", func(t *testing.T) {
		control := freeBSDDialControl(device, addrs, netip.MustParseAddr("192.168.9.9"), 1,
			func(int, netip.Addr) (int, error) {
				t.Fatal("route lookup ran for a foreign pinned source")
				return 0, nil
			},
			func(int, int) error { return nil }, func(int, netip.Addr, int) error { return nil })
		if err := control("tcp4", dst, &review10RawConn{}); err == nil ||
			!strings.Contains(err.Error(), "does not belong") {
			t.Fatalf("control = %v, want a foreign-source error", err)
		}
	})

	t.Run("interface without a family address fails closed", func(t *testing.T) {
		v6Only := []net.Addr{
			&net.IPNet{IP: net.ParseIP("fe80::1"), Mask: net.CIDRMask(64, 128)},
		}
		control := freeBSDDialControl(device, v6Only, netip.Addr{}, 1,
			func(int, netip.Addr) (int, error) { return device.Index, nil },
			func(int, int) error { return nil }, func(int, netip.Addr, int) error { return nil })
		if err := control("tcp4", dst, &review10RawConn{}); err == nil ||
			!strings.Contains(err.Error(), "no IPv4 address") {
			t.Fatalf("control = %v, want a missing-family error", err)
		}
	})

	t.Run("setfib failure fails the dial", func(t *testing.T) {
		setFIBErr := errors.New("fib unavailable")
		control := freeBSDDialControl(device, addrs, netip.Addr{}, 1,
			func(int, netip.Addr) (int, error) { return device.Index, nil },
			func(int, int) error { return setFIBErr },
			func(int, netip.Addr, int) error {
				t.Fatal("bind ran after SO_SETFIB failed")
				return nil
			})
		if err := control("tcp4", dst, &review10RawConn{}); err == nil || !errors.Is(err, setFIBErr) {
			t.Fatalf("control = %v, want the SO_SETFIB failure", err)
		}
	})
}

// silence unused-import linting for syscall if the fake conn signature changes.
var _ syscall.RawConn = (*review10RawConn)(nil)
