//go:build !windows

package dlna

import (
	"net"

	"golang.org/x/net/ipv4"
)

func openPlatformIngressReader(conn *net.UDPConn) (ssdpDatagramReader, error) {
	packetConn := ipv4.NewPacketConn(conn)
	if err := packetConn.SetControlMessage(ipv4.FlagInterface, true); err != nil {
		return nil, err
	}
	return packetConn, nil
}
