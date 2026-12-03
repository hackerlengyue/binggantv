//go:build windows

package dlna

import (
	"net"
	"unsafe"

	"golang.org/x/sys/windows"
)

// openPlatformIngressReader uses Winsock IP_PKTINFO and WSARecvMsg because
// x/net/ipv4 does not implement control messages on Windows.
func openPlatformIngressReader(conn *net.UDPConn) (ssdpDatagramReader, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil, err
	}
	var optErr error
	if err := raw.Control(func(fd uintptr) {
		optErr = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IP, windows.IP_PKTINFO, 1)
	}); err != nil {
		return nil, err
	}
	if optErr != nil {
		return nil, optErr
	}
	return &winPktInfoDatagramReader{
		conn:    conn,
		ptrSize: int(unsafe.Sizeof(uintptr(0))),
	}, nil
}
