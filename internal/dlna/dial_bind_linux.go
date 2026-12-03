//go:build linux

package dlna

import (
	"fmt"
	"net"
	"syscall"
)

// bindPeerDialerToInterface pins every connection opened by dialer to iface
// (or ifIndex) with SO_BINDTODEVICE, so a dial to an Auto-IP or scoped private
// LAN peer cannot leave through a different interface with overlapping routes.
// Binding fails closed: if the interface cannot be resolved or SO_BINDTODEVICE
// fails (including EPERM/EACCES), the dial returns an error.
func bindPeerDialerToInterface(dialer *net.Dialer, iface string, ifIndex int) {
	if iface == "" && ifIndex <= 0 {
		return
	}
	name := iface
	var resolveErr error
	if name == "" {
		device, err := net.InterfaceByIndex(ifIndex)
		if err != nil {
			resolveErr = fmt.Errorf("resolve egress interface index %d: %w", ifIndex, err)
		} else if device.Name == "" {
			resolveErr = fmt.Errorf("resolve egress interface index %d: empty name", ifIndex)
		} else {
			name = device.Name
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
			bindErr = syscall.SetsockoptString(int(fd), syscall.SOL_SOCKET,
				syscall.SO_BINDTODEVICE, name)
		}); err != nil {
			return err
		}
		if bindErr != nil {
			return fmt.Errorf("bind peer dialer to interface %q: %w", name, bindErr)
		}
		return nil
	}
}
