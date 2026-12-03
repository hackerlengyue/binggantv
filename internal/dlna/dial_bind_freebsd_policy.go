//go:build unix

package dlna

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
)

// FreeBSD has no non-privileged way to pin a TCP socket to an interface the way
// Linux (SO_BINDTODEVICE) or Darwin (IP_BOUND_IF) do. Binding only the source
// address is not enough: FreeBSD still routes the SYN through whatever
// interface the routing table picks for the destination, and a more-specific
// route can point out a different NIC than the one whose address was bound.
//
// Egress therefore fails closed unless the destination route can be proven to
// leave through the requested interface. The host's routing tables (FIBs) are
// the enforcement context: a dial applies SO_SETFIB for a FIB whose route for
// the destination resolves to the requested interface index and then binds the
// interface's source address. When no FIB routes the destination out that
// interface, the dial reports a descriptive error before any SYN is sent.
//
// This file holds the platform-independent policy so it can be exercised
// directly by tests on any Unix; dial_bind_freebsd.go supplies the routing
// socket and SO_SETFIB syscalls used in production.

// freeBSDEgressFIB selects the FIB whose route for dst egresses ifaceIndex.
// routeEgress performs the per-FIB routing-socket lookup. A lookup error for
// one FIB does not stop the scan; the first FIB that routes dst out the
// interface wins. No such FIB (or no usable lookup at all) fails closed.
func freeBSDEgressFIB(ifaceIndex int, dst netip.Addr, fibs int,
	routeEgress func(fib int, dst netip.Addr) (int, error)) (int, error) {
	return freeBSDEgressFIBVerified(ifaceIndex, dst, fibs, routeEgress, nil)
}

// freeBSDEgressFIBVerified additionally requires every eligible next hop in
// the selected FIB to use ifaceIndex. FreeBSD equal-cost multipath routes keep
// several next-hop entries for one prefix, while a destination-only RTM_GET
// reports only the first; the flow hash can then send the SYN out another
// interface. routeCandidates enumerates all of them (the routing-table dump
// emits one record per next hop). An empty, unreadable, or mixed set fails
// closed instead of relying on the first lookup.
func freeBSDEgressFIBVerified(ifaceIndex int, dst netip.Addr, fibs int,
	routeEgress func(fib int, dst netip.Addr) (int, error),
	routeCandidates func(fib int, dst netip.Addr) ([]int, error)) (int, error) {
	if ifaceIndex <= 0 {
		return 0, fmt.Errorf("freebsd egress: invalid interface index %d", ifaceIndex)
	}
	dst = dst.Unmap().WithZone("")
	if !dst.IsValid() {
		return 0, fmt.Errorf("freebsd egress: destination address is unknown")
	}
	if fibs <= 0 {
		return 0, fmt.Errorf("freebsd egress: host reports no routing tables")
	}
	var firstErr, ambiguityErr error
	for fib := 0; fib < fibs; fib++ {
		egress, err := routeEgress(fib, dst)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if egress != ifaceIndex {
			continue
		}
		if routeCandidates != nil {
			candidates, err := routeCandidates(fib, dst)
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("freebsd egress: enumerate every next hop for %s in FIB %d: %w", dst, fib, err)
				}
				continue
			}
			if !freeBSDRouteUsesInterface(candidates, ifaceIndex) {
				if ambiguityErr == nil {
					ambiguityErr = freeBSDEgressAmbiguity(fib, dst, ifaceIndex, candidates)
				}
				continue
			}
		}
		return fib, nil
	}
	if ambiguityErr != nil {
		return 0, ambiguityErr
	}
	if firstErr != nil {
		return 0, fmt.Errorf("freebsd egress: no routing table routes %s out interface index %d (route lookup failed: %w)",
			dst, ifaceIndex, firstErr)
	}
	return 0, fmt.Errorf("freebsd egress: no routing table routes %s out interface index %d", dst, ifaceIndex)
}

// freeBSDRouteUsesInterface reports whether candidates is a non-empty set that
// contains only ifaceIndex. Multiple next hops on the one interface are
// acceptable; a single foreign hop or an empty set is not.
func freeBSDRouteUsesInterface(candidates []int, ifaceIndex int) bool {
	if ifaceIndex <= 0 || len(candidates) == 0 {
		return false
	}
	for _, index := range candidates {
		if index != ifaceIndex {
			return false
		}
	}
	return true
}

// freeBSDEgressAmbiguity describes why a FIB cannot prove single-interface
// egress.
func freeBSDEgressAmbiguity(fib int, dst netip.Addr, ifaceIndex int, candidates []int) error {
	if len(candidates) == 0 {
		return fmt.Errorf("freebsd egress: FIB %d has no eligible next hop for %s, cannot prove egress through interface index %d",
			fib, dst, ifaceIndex)
	}
	return fmt.Errorf("freebsd egress: FIB %d has multiple eligible next hops for %s (%v), cannot prove egress through interface index %d",
		fib, dst, candidates, ifaceIndex)
}

// freeBSDDialControl builds the dialer Control callback that enforces egress
// through device. setFIB applies SO_SETFIB to the socket and bind applies the
// source address; both are injected so the enforcement order and fail-closed
// behaviour are testable without a FreeBSD host.
//
// net.Dialer binds dialer.LocalAddr itself after Control returns, so the
// callback must not bind again when a pinned source mirrors that LocalAddr: a
// second bind on an already-bound socket fails with EINVAL on the BSD kernel.
// Only a dynamically selected source (no dialer.LocalAddr) is bound here.
func freeBSDDialControl(device net.Interface, addrs []net.Addr, pinned netip.Addr,
	fibs int, routeEgress func(fib int, dst netip.Addr) (int, error),
	setFIB func(fd int, fib int) error, bind func(fd int, source netip.Addr, ifIndex int) error,
) func(network, address string, raw syscall.RawConn) error {
	return freeBSDDialControlVerified(device, addrs, pinned, fibs, routeEgress, nil, setFIB, bind)
}

// freeBSDDialControlVerified additionally proves that every eligible next hop
// for the destination uses the pinned interface before selecting a FIB.
func freeBSDDialControlVerified(device net.Interface, addrs []net.Addr, pinned netip.Addr,
	fibs int, routeEgress func(fib int, dst netip.Addr) (int, error),
	routeCandidates func(fib int, dst netip.Addr) ([]int, error),
	setFIB func(fd int, fib int) error, bind func(fd int, source netip.Addr, ifIndex int) error,
) func(network, address string, raw syscall.RawConn) error {
	deviceName := device.Name
	if deviceName == "" {
		deviceName = fmt.Sprintf("index %d", device.Index)
	}
	return func(network, address string, raw syscall.RawConn) error {
		remote := parseDialControlAddr(address)
		if !remote.IsValid() {
			return fmt.Errorf("bind peer dialer to interface %q: cannot verify destination %q", deviceName, address)
		}
		source := pinned
		netBindsSource := source.IsValid()
		if netBindsSource {
			if !interfaceCarriesAddr(addrs, source) {
				return fmt.Errorf("peer dial source %s does not belong to egress interface %q", source, deviceName)
			}
		} else {
			ipv6 := ipv6SocketNetwork(network)
			if remote.IsValid() {
				ipv6 = !remote.Is4()
			}
			var ok bool
			source, ok = interfaceSourceAddr(addrs, remote, ipv6)
			if !ok {
				family := "IPv4"
				if ipv6 {
					family = "IPv6"
				}
				return fmt.Errorf("bind peer dialer to interface %q: no %s address on the interface", deviceName, family)
			}
		}
		fib, err := freeBSDEgressFIBVerified(device.Index, remote, fibs, routeEgress, routeCandidates)
		if err != nil {
			return fmt.Errorf("bind peer dialer to interface %q: %w", deviceName, err)
		}
		var setFIBErr, bindErr error
		if err := raw.Control(func(fd uintptr) {
			setFIBErr = setFIB(int(fd), fib)
			if setFIBErr != nil || netBindsSource {
				return
			}
			bindErr = bind(int(fd), source, device.Index)
		}); err != nil {
			return err
		}
		if setFIBErr != nil {
			return fmt.Errorf("bind peer dialer to interface %q: select FIB %d: %w", deviceName, fib, setFIBErr)
		}
		if bindErr != nil {
			return fmt.Errorf("bind peer dialer to interface %q (%s): %w", deviceName, source, bindErr)
		}
		return nil
	}
}

// freeBSDRouteRequestSeq allocates a sequence number for each RTM_GET request.
// The routing socket is shared by every process on the host, so a fixed
// sequence number would let a stale or concurrent reply masquerade as the
// answer to a different query.
var freeBSDRouteRequestSeq atomic.Int32

// nextFreeBSDRouteRequestSeq returns a fresh positive sequence number, wrapping
// back to 1 after the int32 range (the FreeBSD rt_msghdr sequence field type).
func nextFreeBSDRouteRequestSeq() int32 {
	for {
		seq := freeBSDRouteRequestSeq.Add(1)
		if seq > 0 {
			return seq
		}
		freeBSDRouteRequestSeq.CompareAndSwap(seq, 1)
	}
}

// FreeBSD routing-socket constants from sys/net/route.h. They are repeated
// here because golang.org/x/sys/unix exposes RTM_* only on the BSD ports, while
// this policy file builds on every Unix.
const (
	freeBSDRTMVersion = 5
	freeBSDRTMGet     = 4
)

// freeBSDRouteReplyMatches reports whether an RTM_GET reply carries the type of
// the request and both the requesting pid and its sequence number, so replies
// to other queries on the shared routing socket are skipped.
func freeBSDRouteReplyMatches(version, typ uint8, replyPID, replySeq, pid, seq int32) bool {
	return version == freeBSDRTMVersion && typ == freeBSDRTMGet && replyPID == pid && replySeq == seq
}

// freeBSDRouteSelectFIB applies SO_SETFIB before one routing-socket lookup. FIB
// 0 is selected explicitly too: a process can run on a non-zero default FIB
// (setfib(1)), and skipping SO_SETFIB for 0 would silently query that default
// routing table instead. Only a kernel without multi-FIB support (ENOPROTOOPT)
// is tolerated, and only for FIB 0, which is then the sole table.
func freeBSDRouteSelectFIB(fib int, apply func() error) error {
	err := apply()
	if err == nil {
		return nil
	}
	if fib == 0 && errors.Is(err, unix.ENOPROTOOPT) {
		return nil
	}
	return err
}
