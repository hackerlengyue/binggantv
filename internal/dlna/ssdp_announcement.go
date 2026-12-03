package dlna

import (
	"context"
	"errors"
	"net"
	"syscall"

	"golang.org/x/net/ipv4"
)

// announcementSocketDisableMulticastAll clears IP_MULTICAST_ALL on Linux
// before bind() so multicast packets joined by other sockets cannot queue
// before IP_PKTINFO is enabled. It is a seam so tests can observe setup order.
var announcementSocketDisableMulticastAll = disableAnnouncementMulticastAll

// announcementSocketConfigure disables IP_MULTICAST_ALL on an opened socket as
// defense-in-depth before joining. It is a seam so tests can observe order.
var announcementSocketConfigure = configureAnnouncementSocket

// announcementSocketBind opens the not-yet-joined SSDP announcement socket on
// the multicast group's port. SO_REUSEADDR/SO_REUSEPORT mirror
// net.ListenMulticastUDP so one listener per LAN interface can coexist on port
// 1900. It is a seam so tests can observe the setup ordering below.
var announcementSocketBind = func(group *net.UDPAddr) (*net.UDPConn, error) {
	listenConfig := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
		var optionErr error
		if err := raw.Control(func(fd uintptr) {
			if err := setAnnouncementSocketReuse(fd); err != nil {
				optionErr = err
				return
			}
			optionErr = announcementSocketDisableMulticastAll(fd)
		}); err != nil {
			return err
		}
		return optionErr
	}}
	packetConn, err := listenConfig.ListenPacket(context.Background(), "udp4", group.String())
	if err != nil {
		return nil, err
	}
	conn, ok := packetConn.(*net.UDPConn)
	if !ok {
		_ = packetConn.Close()
		return nil, errors.New("SSDP announcement socket is not UDP")
	}
	return conn, nil
}

// announcementSocketJoin joins the SSDP group on iface, reproducing the
// socket options ListenMulticastUDP applies after its own join. It is a seam
// for the same ordering test.
var announcementSocketJoin = func(conn *net.UDPConn, iface *net.Interface, group net.IP) error {
	packetConn := ipv4.NewPacketConn(conn)
	if iface != nil {
		if err := packetConn.SetMulticastInterface(iface); err != nil {
			return err
		}
	}
	if err := packetConn.SetMulticastLoopback(false); err != nil {
		return err
	}
	if iface == nil {
		return joinAnnouncementDefaultGroup(conn, group)
	}
	return packetConn.JoinGroup(iface, &net.UDPAddr{IP: group})
}

// joinAnnouncementDefaultGroup joins group using IP_ADD_MEMBERSHIP with
// Interface set to INADDR_ANY (0.0.0.0), matching net.ListenMulticastUDP's
// kernel-selected fallback. On Darwin, ipv4.PacketConn.JoinGroup(nil, group)
// fails with EADDRNOTAVAIL, so issuing the raw IPMreq join directly preserves
// both the nil-interface fallback and pre-join ingress metadata setup.
func joinAnnouncementDefaultGroup(conn *net.UDPConn, group net.IP) error {
	ip4 := group.To4()
	if ip4 == nil {
		return errors.New("SSDP multicast group is not IPv4")
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var joinErr error
	if err := raw.Control(func(fd uintptr) {
		joinErr = joinMulticastGroupAnyInterface(fd, [4]byte(ip4))
	}); err != nil {
		return err
	}
	return joinErr
}

// listenAnnouncementMulticastSocket opens one announcement socket with
// IP_MULTICAST_ALL cleared before bind() and per-packet ingress metadata
// enabled BEFORE the multicast group is joined. On Linux AF_INET UDP sockets
// default to IP_MULTICAST_ALL=1, so binding first would let datagrams for
// groups joined by other sockets queue without IP_PKTINFO; clearing it in
// ListenConfig.Control and again before joining closes that race even when
// announcementSocketBind is stubbed. The kernel records ancillary data
// (IP_PKTINFO / IP_RECVIF) when a datagram is queued, so an early Auto-IP
// NOTIFY that arrives while setup is still running would otherwise carry no
// interface index and be discarded as unscoped (notably on Darwin). Joining
// first and enabling metadata later leaves that race open; enabling the plain
// fallback reader is harmless when the platform refuses the option.
func listenAnnouncementMulticastSocket(iface *net.Interface, group *net.UDPAddr) (*net.UDPConn, error) {
	conn, err := announcementSocketBind(group)
	if err != nil {
		return nil, err
	}
	if err := announcementSocketConfigure(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = newSSDPDatagramReader(conn)
	if err := announcementSocketJoin(conn, iface, group.IP); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}
