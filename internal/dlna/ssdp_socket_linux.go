//go:build linux

package dlna

import (
	"net"

	"golang.org/x/sys/unix"
)

// disableAnnouncementMulticastAll clears IP_MULTICAST_ALL on a raw Linux
// socket fd before bind() so multicast packets joined by other sockets cannot
// queue before IP_PKTINFO and group membership are configured.
func disableAnnouncementMulticastAll(fd uintptr) error {
	return unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MULTICAST_ALL, 0)
}

// configureAnnouncementSocket disables IP_MULTICAST_ALL on Linux multicast
// listeners so the kernel does not deliver multicast packets joined only by
// other sockets on unrelated interfaces.
func configureAnnouncementSocket(conn *net.UDPConn) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var optionErr error
	if err := raw.Control(func(fd uintptr) {
		optionErr = disableAnnouncementMulticastAll(fd)
	}); err != nil {
		return err
	}
	return optionErr
}
