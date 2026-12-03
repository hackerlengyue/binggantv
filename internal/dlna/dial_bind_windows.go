//go:build windows

package dlna

import (
	"fmt"
	"net"
	"syscall"
)

// winsockIPv6UnicastIF is Winsock's IPV6_UNICAST_IF socket option, set at
// IPPROTO_IPV6 with the interface index in host byte order. The IPv4
// IP_UNICAST_IF option is rejected with WSAENOPROTOOPT on an AF_INET6 socket,
// so an IPv6 peer dial must use this option instead.
const winsockIPv6UnicastIF = 31

// bindPeerDialerToInterface pins every connection opened by dialer to iface
// (or ifIndex) with Winsock IP_UNICAST_IF (IPv4) or IPV6_UNICAST_IF (IPv6), so
// a dial to an Auto-IP or scoped private LAN peer cannot leave through another
// interface with overlapping routes. Binding fails closed on lookup or
// setsockopt errors.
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
			bindErr = bindUnicastInterface(fd, network, index)
		}); err != nil {
			return err
		}
		if bindErr != nil {
			return fmt.Errorf("bind peer dialer to interface %q (index %d): %w", iface, index, bindErr)
		}
		return nil
	}
}

// bindUnicastInterface applies Winsock's family-appropriate unicast-interface
// option: IPV6_UNICAST_IF with the interface index in host byte order on an
// AF_INET6 socket, and IP_UNICAST_IF with the index in network byte order on an
// AF_INET socket. Using the IPv4 option on an IPv6 socket fails with
// WSAENOPROTOOPT.
func bindUnicastInterface(fd uintptr, network string, index int) error {
	if ipv6SocketNetwork(network) {
		return syscall.SetsockoptInt(syscall.Handle(fd),
			syscall.IPPROTO_IPV6, winsockIPv6UnicastIF, index)
	}
	return syscall.SetsockoptInet4Addr(
		syscall.Handle(fd),
		syscall.IPPROTO_IP,
		winsockIPUnicastIF,
		encodeWindowsIPUnicastIF(index),
	)
}
