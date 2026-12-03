package dlna

import (
	"encoding/binary"
	"errors"
	"net"
	"time"

	"golang.org/x/net/ipv4"
)

const (
	winsockIPProtoIP   = 0
	winsockIP_PKTINFO  = 19 // 0x13
	winsockIPUnicastIF = 31
	winsockMsgTrunc    = 0x0100
	winsockMsgCTrunc   = 0x0200
)

// errDatagramTruncated signals that a UDP datagram exceeded the receive buffer
// (MSG_TRUNC) and was silently truncated by the OS, so callers must discard it.
var errDatagramTruncated = errors.New("UDP datagram truncated")

// encodeWindowsIPUnicastIF encodes an interface index in network byte order for
// Winsock IPPROTO_IP / IP_UNICAST_IF (DWORD htonl(ifIndex)).
func encodeWindowsIPUnicastIF(ifIndex int) [4]byte {
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], uint32(ifIndex))
	return buf
}

// udpMsgReader is the minimal ReadMsgUDP surface shared by *net.UDPConn and
// unit-test fakes covering the Windows IP_PKTINFO / WSARecvMsg path.
type udpMsgReader interface {
	ReadMsgUDP(b, oob []byte) (n, oobn, flags int, addr *net.UDPAddr, err error)
	SetReadDeadline(t time.Time) error
	Close() error
}

// winPktInfoDatagramReader reads UDP datagrams via ReadMsgUDP (backed by
// WSARecvMsg on Windows) and extracts the kernel-reported ingress interface
// from Winsock IP_PKTINFO control messages.
type winPktInfoDatagramReader struct {
	conn    udpMsgReader
	ptrSize int
}

func (r *winPktInfoDatagramReader) ReadFrom(p []byte) (int, *ipv4.ControlMessage, net.Addr, error) {
	var oob [256]byte
	n, oobn, flags, from, err := r.conn.ReadMsgUDP(p, oob[:])
	if err != nil {
		// Winsock can report WSAEMSGSIZE without MSG_TRUNC in msg.Flags (for
		// example when the control buffer overflows). Treat every truncation
		// signal as a discarded datagram so the discovery reader loop keeps
		// running instead of ending the scan on one oversized packet.
		if isDatagramTruncated(flags, err) || flags&winsockMsgCTrunc != 0 {
			if from == nil {
				return n, nil, nil, errDatagramTruncated
			}
			return n, nil, from, errDatagramTruncated
		}
		if from == nil {
			return n, nil, nil, err
		}
		return n, nil, from, err
	}
	if from == nil {
		if flags&winsockMsgTrunc != 0 {
			return n, nil, nil, errDatagramTruncated
		}
		return n, nil, nil, nil
	}
	if flags&winsockMsgTrunc != 0 {
		return n, nil, from, errDatagramTruncated
	}
	if flags&winsockMsgCTrunc != 0 {
		// Control data was truncated; refuse partial metadata rather than
		// guessing ingress.
		return n, nil, from, nil
	}
	cm := parseWindowsIPv4PktInfo(oob[:oobn], r.ptrSize)
	return n, cm, from, nil
}

func (r *winPktInfoDatagramReader) SetReadDeadline(t time.Time) error {
	return r.conn.SetReadDeadline(t)
}

func (r *winPktInfoDatagramReader) Close() error {
	return r.conn.Close()
}

// parseWindowsIPv4PktInfo parses Winsock WSACMSGHDR control messages looking
// for IPPROTO_IP / IP_PKTINFO (IN_PKTINFO { IN_ADDR ipi_addr; ULONG ipi_ifindex; }).
// ptrSize must be 4 (32-bit Windows) or 8 (64-bit Windows), matching SIZE_T in
// WSACMSGHDR.
func parseWindowsIPv4PktInfo(oob []byte, ptrSize int) *ipv4.ControlMessage {
	if ptrSize != 4 && ptrSize != 8 {
		return nil
	}
	hdrLen := ptrSize + 8
	for offset := 0; offset+hdrLen <= len(oob); {
		var cmsgLen uint64
		if ptrSize == 8 {
			cmsgLen = binary.LittleEndian.Uint64(oob[offset : offset+8])
		} else {
			cmsgLen = uint64(binary.LittleEndian.Uint32(oob[offset : offset+4]))
		}
		level := int32(binary.LittleEndian.Uint32(oob[offset+ptrSize : offset+ptrSize+4]))
		cmsgType := int32(binary.LittleEndian.Uint32(oob[offset+ptrSize+4 : offset+ptrSize+8]))
		if cmsgLen < uint64(hdrLen) || cmsgLen > uint64(len(oob)-offset) {
			return nil
		}
		if level == winsockIPProtoIP && cmsgType == winsockIP_PKTINFO {
			data := oob[offset+hdrLen : offset+int(cmsgLen)]
			if len(data) < 8 {
				return nil
			}
			ifIndex := int(binary.LittleEndian.Uint32(data[4:8]))
			if ifIndex <= 0 {
				return nil
			}
			dst := make(net.IP, 4)
			copy(dst, data[0:4])
			return &ipv4.ControlMessage{
				Dst:     dst,
				IfIndex: ifIndex,
			}
		}
		aligned := (int(cmsgLen) + ptrSize - 1) &^ (ptrSize - 1)
		if aligned <= 0 || offset+aligned <= offset {
			break
		}
		offset += aligned
	}
	return nil
}
