//go:build unix

package dlna

// Wave-5 Lane W5-7 Codex review #12 regression coverage for finding 4: FreeBSD
// equal-cost multipath routes can egress through any next hop, while a
// destination-only RTM_GET reports only the first one. The policy therefore
// accepts a FIB only when every eligible next hop uses the pinned interface,
// and fails closed when the set is empty, unreadable, or mixed.

import (
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
)

// TestWave5Review12FreeBSDECMPFIBSelection covers the FIB policy: an ambiguous
// next-hop set is rejected even when RTM_GET reported the pinned interface.
func TestWave5Review12FreeBSDECMPFIBSelection(t *testing.T) {
	const ifaceIndex = 3
	dst := netip.MustParseAddr("192.168.1.50")

	egress := func(int, netip.Addr) (int, error) { return ifaceIndex, nil }
	candidates := func(got []int, err error) func(int, netip.Addr) ([]int, error) {
		return func(int, netip.Addr) ([]int, error) { return got, err }
	}

	t.Run("mixed next hops fail closed", func(t *testing.T) {
		fib, err := freeBSDEgressFIBVerified(ifaceIndex, dst, 1, egress,
			candidates([]int{ifaceIndex, 9}, nil))
		if err == nil || !strings.Contains(err.Error(), "multiple eligible next hops") {
			t.Fatalf("freeBSDEgressFIBVerified = (%d, %v), want an ECMP fail-closed error", fib, err)
		}
	})

	t.Run("every next hop on the pinned interface is accepted", func(t *testing.T) {
		fib, err := freeBSDEgressFIBVerified(ifaceIndex, dst, 1, egress,
			candidates([]int{ifaceIndex, ifaceIndex}, nil))
		if err != nil || fib != 0 {
			t.Fatalf("freeBSDEgressFIBVerified = (%d, %v), want (0, nil)", fib, err)
		}
	})

	t.Run("empty next-hop set fails closed", func(t *testing.T) {
		if _, err := freeBSDEgressFIBVerified(ifaceIndex, dst, 1, egress, candidates(nil, nil)); err == nil {
			t.Fatal("freeBSDEgressFIBVerified accepted an unproven route")
		}
	})

	t.Run("ambiguous first FIB falls through to a proven one", func(t *testing.T) {
		fib, err := freeBSDEgressFIBVerified(ifaceIndex, dst, 2,
			func(int, netip.Addr) (int, error) { return ifaceIndex, nil },
			func(fib int, _ netip.Addr) ([]int, error) {
				if fib == 0 {
					return []int{ifaceIndex, 9}, nil
				}
				return []int{ifaceIndex}, nil
			})
		if err != nil || fib != 1 {
			t.Fatalf("freeBSDEgressFIBVerified = (%d, %v), want FIB 1", fib, err)
		}
	})

	t.Run("unreadable next-hop set fails closed", func(t *testing.T) {
		lookupErr := errors.New("route dump unavailable")
		if _, err := freeBSDEgressFIBVerified(ifaceIndex, dst, 1, egress, candidates(nil, lookupErr)); err == nil {
			t.Fatal("freeBSDEgressFIBVerified accepted a route whose next hops could not be read")
		}
	})

	// The compatibility wrapper still honours its single-egress callback.
	if fib, err := freeBSDEgressFIB(ifaceIndex, dst, 1, egress); err != nil || fib != 0 {
		t.Fatalf("freeBSDEgressFIB = (%d, %v), want (0, nil)", fib, err)
	}
}

// TestWave5Review12FreeBSDECMPDialControl covers the dial path: no socket
// option runs for an ambiguous next-hop set, and a proven set still applies
// SO_SETFIB before the source bind.
func TestWave5Review12FreeBSDECMPDialControl(t *testing.T) {
	device := net.Interface{Index: 3, Name: "lan0"}
	addrs := []net.Addr{
		&net.IPNet{IP: net.IPv4(192, 168, 1, 10), Mask: net.CIDRMask(24, 32)},
	}
	const dst = "192.168.1.50:49152"

	t.Run("mixed next hops fail closed before the socket is touched", func(t *testing.T) {
		control := freeBSDDialControlVerified(device, addrs, netip.Addr{}, 1,
			func(int, netip.Addr) (int, error) { return device.Index, nil },
			func(int, netip.Addr) ([]int, error) { return []int{device.Index, 9}, nil },
			func(int, int) error {
				t.Fatal("SO_SETFIB ran for an ambiguous multipath route")
				return nil
			},
			func(int, netip.Addr, int) error {
				t.Fatal("bind ran for an ambiguous multipath route")
				return nil
			})
		raw := &review10RawConn{descriptor: 7}
		if err := control("tcp4", dst, raw); err == nil || !strings.Contains(err.Error(), "multiple eligible next hops") {
			t.Fatalf("control = %v, want an ECMP fail-closed error", err)
		}
		if raw.controlCalled {
			t.Fatal("control touched the socket before proving every next hop")
		}
	})

	t.Run("single-interface multipath is accepted", func(t *testing.T) {
		var fibCalls, bindCalls int
		var gotSource netip.Addr
		control := freeBSDDialControlVerified(device, addrs, netip.Addr{}, 1,
			func(int, netip.Addr) (int, error) { return device.Index, nil },
			func(int, netip.Addr) ([]int, error) { return []int{device.Index, device.Index}, nil },
			func(int, int) error {
				fibCalls++
				return nil
			},
			func(_ int, source netip.Addr, _ int) error {
				bindCalls++
				gotSource = source
				return nil
			})
		if err := control("tcp4", dst, &review10RawConn{descriptor: 7}); err != nil {
			t.Fatalf("control = %v, want nil", err)
		}
		if fibCalls != 1 || bindCalls != 1 || gotSource != netip.MustParseAddr("192.168.1.10") {
			t.Fatalf("setfib=%d bind=%d source=%s, want one of each for 192.168.1.10",
				fibCalls, bindCalls, gotSource)
		}
	})

	if freeBSDRouteUsesInterface(nil, 3) {
		t.Fatal("freeBSDRouteUsesInterface accepted an empty next-hop set")
	}
	if freeBSDRouteUsesInterface([]int{3, 9}, 3) {
		t.Fatal("freeBSDRouteUsesInterface accepted a foreign next hop")
	}
	if !freeBSDRouteUsesInterface([]int{3, 3}, 3) {
		t.Fatal("freeBSDRouteUsesInterface rejected a single-interface set")
	}
}
