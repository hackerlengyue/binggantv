//go:build freebsd

package dlna

import (
	"fmt"
	"net"
	"net/netip"
	"syscall"

	"golang.org/x/sys/unix"
)

// freeBSDSOFIB is FreeBSD's SO_SETFIB socket option number. It selects the
// routing table (FIB) a socket uses for route lookups and transmissions, which
// is the only interface-specific routing context FreeBSD exposes without root.
const freeBSDSOFIB = 0x1014

// bindPeerDialerToInterface pins every connection opened by dialer to iface on
// FreeBSD. FreeBSD has neither SO_BINDTODEVICE nor a non-privileged
// device-binding socket option (IP_BINDANY requires root), and binding only the
// source address does not stop the routing table from sending the SYN out a
// different NIC when a more-specific route points elsewhere. Egress is
// therefore enforced through a routing table (FIB): the dial selects the FIB
// whose route for the destination leaves through the requested interface and
// then binds that interface's source address. Binding fails closed when the
// interface cannot be resolved, carries no address of the dialed family, or no
// FIB routes the destination out the interface.
func bindPeerDialerToInterface(dialer *net.Dialer, iface string, ifIndex int) {
	if iface == "" && ifIndex <= 0 {
		return
	}
	device, resolveErr := resolveEgressInterface(iface, ifIndex)
	var addrs []net.Addr
	if resolveErr == nil {
		deviceAddrs, err := device.Addrs()
		if err != nil {
			resolveErr = fmt.Errorf("resolve egress interface %q addresses: %w", device.Name, err)
		} else {
			addrs = deviceAddrs
		}
	}
	previous := dialer.Control
	if resolveErr != nil {
		dialer.Control = func(network, address string, raw syscall.RawConn) error {
			if previous != nil {
				if err := previous(network, address, raw); err != nil {
					return err
				}
			}
			return resolveErr
		}
		return
	}
	fibs, fibsErr := freeBSDNetFIBs()
	// Resolve a wildcard LocalAddr before Control is installed: net.Dialer
	// binds the resolved address itself, and a Control-side bind would then be
	// a second bind (EINVAL on FreeBSD). For an empty-IP LocalAddr (port-only),
	// clear LocalAddr and bind the family-matched interface address with that
	// port inside Control.
	resolveWildcardDialerSource(dialer, *device, addrs)
	localPort := extractEmptyIPLocalPort(dialer)
	control := freeBSDDialControlVerified(*device, addrs, dialerLocalIP(dialer), fibs,
		freeBSDRouteEgress, freeBSDRouteCandidates, freeBSDSetFIB,
		func(fd int, source netip.Addr, ifIndex int) error {
			return syscall.Bind(fd, sockaddrForSourcePort(source, ifIndex, localPort))
		})
	dialer.Control = func(network, address string, raw syscall.RawConn) error {
		if previous != nil {
			if err := previous(network, address, raw); err != nil {
				return err
			}
		}
		if fibsErr != nil {
			return fibsErr
		}
		return control(network, address, raw)
	}
}

// freeBSDSetFIB selects the routing table for the dialing socket before it is
// bound and connected, so both the route lookup and the SYN use that FIB.
func freeBSDSetFIB(fd, fib int) error {
	if fib < 0 {
		return fmt.Errorf("invalid FIB %d", fib)
	}
	return unix.SetsockoptInt(fd, unix.SOL_SOCKET, freeBSDSOFIB, fib)
}

// resolveEgressInterface resolves the interface to pin, preferring an explicit
// index and failing closed on an empty or invalid identity.
func resolveEgressInterface(iface string, ifIndex int) (*net.Interface, error) {
	if ifIndex > 0 {
		device, err := net.InterfaceByIndex(ifIndex)
		if err != nil {
			return nil, fmt.Errorf("resolve egress interface index %d: %w", ifIndex, err)
		}
		if device.Name == "" {
			return nil, fmt.Errorf("resolve egress interface index %d: empty name", ifIndex)
		}
		return device, nil
	}
	device, err := net.InterfaceByName(iface)
	if err != nil {
		return nil, fmt.Errorf("resolve egress interface %q: %w", iface, err)
	}
	if device.Index <= 0 {
		return nil, fmt.Errorf("resolve egress interface %q: invalid index %d", iface, device.Index)
	}
	return device, nil
}

// freeBSDBindSource binds the interface's source address, scoping link-local
// IPv6 sources to the interface index.
func freeBSDBindSource(fd int, source netip.Addr, ifIndex int) error {
	return syscall.Bind(fd, sockaddrForSource(source, ifIndex))
}
