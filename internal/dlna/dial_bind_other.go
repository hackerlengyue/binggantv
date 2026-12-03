//go:build !linux && !darwin && !windows && !freebsd

package dlna

import (
	"fmt"
	"net"
	"syscall"
)

// bindPeerDialerToInterface fails closed on platforms without an implemented
// interface-binding socket option whenever a scoped interface bind is requested.
func bindPeerDialerToInterface(dialer *net.Dialer, iface string, ifIndex int) {
	if iface == "" && ifIndex <= 0 {
		return
	}
	previous := dialer.Control
	dialer.Control = func(network, address string, raw syscall.RawConn) error {
		if previous != nil {
			if err := previous(network, address, raw); err != nil {
				return err
			}
		}
		return fmt.Errorf("interface-scoped peer dial to %q (index %d) is unsupported on this platform", iface, ifIndex)
	}
}
