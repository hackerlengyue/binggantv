//go:build darwin

package dlna

import (
	"fmt"
	"net"
	"syscall"
)

// ipv6BoundIF is Darwin's IPV6_BOUND_IF socket option, set at IPPROTO_IPV6.
// The IPv4 IP_BOUND_IF option below is rejected with EINVAL on an AF_INET6
// socket, so an IPv6 peer dial must use this option instead.
const ipv6BoundIF = 125

// bindPeerDialerToInterface pins every connection opened by dialer to iface
// (or ifIndex) with IP_BOUND_IF (IPv4) or IPV6_BOUND_IF (IPv6), so a dial to an
// Auto-IP or scoped private LAN peer cannot leave through a different interface
// with overlapping routes. Binding fails closed: if the interface cannot be
// resolved or the socket option fails, the dial returns an error.
func bindPeerDialerToInterface(dialer *net.Dialer, iface string, ifIndex int) {
	if iface == "" && ifIndex <= 0 {
		return
	}
	index := ifIndex
	var resolveErr error
	if index <= 0 {
		device, err := net.InterfaceByName(iface)
		if err != nil {
			resolveErr = fmt.Errorf("resolve egress interface %q: %w", iface, err)
		} else if device.Index <= 0 {
			resolveErr = fmt.Errorf("resolve egress interface %q: invalid index %d", iface, device.Index)
		} else {
			index = device.Index
		}
	}
	previous := dialer.Control
	dialer.Control = func(network, address string, raw syscall.RawConn) error {
		if previous != nil {
			if err := previous(network, address, raw); err != nil {
				return err
			}
		}
		if resolveErr != nil {
			return resolveErr
		}
		var bindErr error
		if err := raw.Control(func(fd uintptr) {
			if ipv6SocketNetwork(network) {
				bindErr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IPV6,
					ipv6BoundIF, index)
				return
			}
			bindErr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP,
				syscall.IP_BOUND_IF, index)
		}); err != nil {
			return err
		}
		if bindErr != nil {
			return fmt.Errorf("bind peer dialer to interface %q (index %d): %w", iface, index, bindErr)
		}
		return nil
	}
}
