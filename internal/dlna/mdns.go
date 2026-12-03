package dlna

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"golang.org/x/net/ipv4"
)

// Pure-Go mDNS fallback for ".local" renderer names. CGO_ENABLED=0 Linux
// builds have no NSS mDNS module, so net.DefaultResolver cannot resolve the
// names Apple Bonjour or Avahi renderers advertise. The fallback sends bounded
// A-record queries scoped to the announcing link when known, validates origin
// port/on-link provenance, query identity, and full packet structure, and
// applies the same announcing-IPv4 verification as the system resolver path.
const (
	mdnsPort  = 5353
	mdnsGroup = "224.0.0.251:5353"
	// mdnsQueryTimeout bounds the whole fallback, across every interface.
	mdnsQueryTimeout = 500 * time.Millisecond
	// mdnsMaxInterfaces, mdnsMaxResponses, and mdnsMaxPacketSize bound the
	// sockets, packets, and reads one lookup may spend.
	mdnsMaxInterfaces = 8
	mdnsMaxResponses  = 16
	mdnsMaxPacketSize = 9000
	// mdnsMaxTotalRecords bounds resource records per packet.
	mdnsMaxTotalRecords = 256
)

// isMDNSHost reports whether host is a name the multicast DNS fallback may
// answer. Only the .local domain is mDNS.
func isMDNSHost(host string) bool {
	labels, ok := parseMDNSQueryLabels(host)
	if !ok || len(labels) < 2 {
		return false
	}
	return equalFoldASCII(labels[len(labels)-1], []byte("local"))
}

// lookupMDNSPeer is the bounded mDNS resolver used when the system resolver
// fails, is slow, or lacks the announcing peer for a .local name. Tests
// replace it to keep hostname pinning deterministic.
var lookupMDNSPeer = func(ctx context.Context, host string, link PeerLink) ([]netip.Addr, error) {
	return mdnsLookupPeer(ctx, host, link, mdnsInterfacesForLink(link, ssdpInterfaces()))
}

// mdnsListenUDP is a seam so tests can observe the exact local IP mdnsQueryDial
// binds without requiring secondary host IP aliases.
var mdnsListenUDP = net.ListenUDP

// mdnsQueryDial opens the query socket for one interface and returns the
// multicast destination. Tests replace it with a loopback socket so the mDNS
// exchange stays deterministic.
var mdnsQueryDial = func(iface ssdpInterface) (net.PacketConn, net.Addr, error) {
	group, err := net.ResolveUDPAddr("udp4", mdnsGroup)
	if err != nil {
		return nil, nil, err
	}
	local := &net.UDPAddr{}
	if iface.ip != [4]byte{} {
		local.IP = net.IP(iface.ip[:])
	}
	conn, err := mdnsListenUDP("udp4", local)
	if err != nil {
		return nil, nil, err
	}
	if err := configureMDNSMulticast(conn, iface); err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("configure mDNS multicast interface: %w", err)
	}
	return conn, group, nil
}

var configureMDNSMulticast = func(conn *net.UDPConn, iface ssdpInterface) error {
	if iface.device.Index > 0 {
		return ipv4.NewPacketConn(conn).SetMulticastInterface(&iface.device)
	}
	if iface.ip != [4]byte{} {
		return configureMulticast(conn, iface.ip)
	}
	return nil
}

var openMDNSIngressReader = func(conn net.PacketConn) (ssdpDatagramReader, error) {
	udpConn, ok := conn.(*net.UDPConn)
	if !ok {
		return nil, errors.New("mDNS ingress metadata requires a UDP socket")
	}
	return openPlatformIngressReader(udpConn)
}

// mdnsInterfacesForLink narrows the mDNS query interfaces to the SSDP ingress
// interface carried by link whenever one is known, so a same-named device on
// another attached LAN cannot hide the renderer on the announcing link. It also
// updates the selected interface's bind IP to link's peer-specific source
// address when valid for that interface, so a multi-homed renderer can deliver
// its unicast mDNS reply back to the subnet it can route to.
func mdnsInterfacesForLink(link PeerLink, available []ssdpInterface) []ssdpInterface {
	if link.InterfaceIndex <= 0 && link.Interface == "" {
		return available
	}
	if link.InterfaceIndex > 0 {
		for _, iface := range available {
			if iface.device.Index == link.InterfaceIndex {
				return []ssdpInterface{mdnsInterfaceForPeer(iface, link)}
			}
		}
	} else if link.Interface != "" {
		for _, iface := range available {
			if iface.device.Name == link.Interface {
				return []ssdpInterface{mdnsInterfaceForPeer(iface, link)}
			}
		}
	}
	scoped := ssdpInterface{
		device: net.Interface{Index: link.InterfaceIndex, Name: link.Interface},
	}
	if link.LocalAddr.IsValid() && link.LocalAddr.Unmap().Is4() {
		scoped.ip = link.LocalAddr.Unmap().As4()
	}
	return []ssdpInterface{scoped}
}

// mdnsInterfaceForPeer binds iface to the peer-specific IPv4 source address for
// link whenever that address belongs to iface, preserving interface metadata
// (device, prefixes, locals) for multicast routing and ingress checks.
func mdnsInterfaceForPeer(iface ssdpInterface, link PeerLink) ssdpInterface {
	scopedToIface := (link.InterfaceIndex > 0 && iface.device.Index == link.InterfaceIndex) ||
		(link.InterfaceIndex <= 0 && link.Interface != "" && iface.device.Name == link.Interface)
	if link.LocalAddr.IsValid() {
		local := link.LocalAddr.Unmap().WithZone("")
		if mdnsLocalAddrAllowed(iface, local, scopedToIface) {
			iface.ip = local.As4()
			return iface
		}
	}
	if link.Addr.IsValid() {
		peer := link.Addr.Unmap().WithZone("")
		if peer.Is4() {
			if local, ok := iface.localAddrForPeer(peer); ok && local.Is4() {
				iface.ip = local.As4()
			}
		}
	}
	return iface
}

func mdnsLocalAddrAllowed(iface ssdpInterface, local netip.Addr, scopedToIface bool) bool {
	if !local.IsValid() || !local.Is4() || local.IsUnspecified() || local.IsMulticast() {
		return false
	}
	if len(iface.locals) > 0 {
		for _, candidate := range iface.locals {
			if candidate.IsValid() && candidate.Addr().Unmap() == local {
				return true
			}
		}
		return false
	}
	if len(iface.prefixes) > 0 {
		for _, prefix := range iface.prefixes {
			if prefix.IsValid() && prefix.Contains(local) {
				return true
			}
		}
		return false
	}
	return scopedToIface || iface.ip == [4]byte{}
}

// mdnsLookupA performs the bounded A-record query for host without peer-IP
// filtering.
func mdnsLookupA(ctx context.Context, host string, interfaces []ssdpInterface) ([]netip.Addr, error) {
	return mdnsLookupPeer(ctx, host, PeerLink{}, interfaces)
}

// mdnsLookupPeer performs the bounded A-record query for host. When link
// carries a valid peer IPv4 address, it continues reading bounded responses (and
// remaining interfaces when unscoped) until a valid response verifies the
// announcing peer, instead of stopping on the first unrelated A record.
func mdnsLookupPeer(ctx context.Context, host string, link PeerLink, interfaces []ssdpInterface) ([]netip.Addr, error) {
	if _, ok := parseMDNSQueryLabels(host); !ok {
		return nil, errors.New("mDNS host name is not a valid .local name")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var peerAddr netip.Addr
	if link.Addr.IsValid() && link.Addr.Unmap().Is4() {
		peerAddr = link.Addr.Unmap().WithZone("")
	}
	if len(interfaces) == 0 {
		// No selected interface: ask the kernel to choose one.
		interfaces = []ssdpInterface{{}}
	}
	if len(interfaces) > mdnsMaxInterfaces {
		interfaces = interfaces[:mdnsMaxInterfaces]
	}
	deadline := time.Now().Add(mdnsQueryTimeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	perInterface := mdnsQueryTimeout / time.Duration(len(interfaces))
	if perInterface < 50*time.Millisecond {
		perInterface = 50 * time.Millisecond
	}
	var lastErr error
	for _, iface := range interfaces {
		if ctx.Err() != nil || time.Now().After(deadline) {
			break
		}
		if link.InterfaceIndex > 0 && iface.device.Index != link.InterfaceIndex {
			lastErr = errors.New("mDNS query interface does not match SSDP ingress")
			continue
		}
		if iface.device.Index <= 0 && link.Interface != "" {
			device, err := net.InterfaceByName(link.Interface)
			if err != nil {
				lastErr = err
				continue
			}
			iface.device = *device
		}
		queryID := newMDNSQueryID()
		query, err := buildMDNSQueryWithID(host, queryID)
		if err != nil {
			return nil, err
		}
		iface = mdnsInterfaceForPeer(iface, link)
		conn, destination, err := mdnsQueryDial(iface)
		if err != nil {
			lastErr = err
			continue
		}
		// Enable ingress metadata before a responder can send to this socket.
		var ingressReader ssdpDatagramReader
		if iface.device.Index > 0 {
			ingressReader, err = openMDNSIngressReader(conn)
			if err != nil {
				lastErr = fmt.Errorf("enable mDNS ingress metadata: %w", err)
				_ = conn.Close()
				continue
			}
		}
		stopConn := context.AfterFunc(ctx, func() { _ = conn.Close() })
		attemptDeadline := time.Now().Add(perInterface)
		if deadline.Before(attemptDeadline) {
			attemptDeadline = deadline
		}
		_ = conn.SetReadDeadline(attemptDeadline)
		if _, err := conn.WriteTo(query, destination); err != nil {
			lastErr = err
			stopConn()
			_ = conn.Close()
			continue
		}

		// Allocate one sentinel byte past mdnsMaxPacketSize so oversized UDP
		// datagrams cannot silently truncate to a valid mdnsMaxPacketSize-byte
		// prefix on Unix sockets, and check MSG_TRUNC where ReadMsgUDP exposes it.
		buffer := make([]byte, mdnsMaxPacketSize+1)
		for responses := 0; responses < mdnsMaxResponses; responses++ {
			if ctx.Err() != nil {
				break
			}
			var (
				n         int
				src       net.Addr
				truncated bool
				rErr      error
			)
			if ingressReader != nil {
				var cmIfIndex int
				readN, cm, from, err := ingressReader.ReadFrom(buffer)
				n = readN
				if cm != nil {
					cmIfIndex = cm.IfIndex
				}
				src, rErr = from, err
				if errors.Is(rErr, errDatagramTruncated) || isDatagramTruncated(0, rErr) {
					continue
				}
				if rErr == nil && cmIfIndex != iface.device.Index {
					continue
				}
			} else if msgConn, ok := conn.(udpMsgReader); ok {
				var (
					flags int
					from  *net.UDPAddr
				)
				n, _, flags, from, rErr = msgConn.ReadMsgUDP(buffer, nil)
				if from != nil {
					src = from
				}
				truncated = isDatagramTruncated(flags, rErr)
			} else {
				n, src, rErr = conn.ReadFrom(buffer)
				truncated = isDatagramTruncated(0, rErr)
			}
			if truncated {
				continue
			}
			if rErr != nil {
				lastErr = rErr
				break
			}
			if n > mdnsMaxPacketSize {
				continue
			}
			if !mdnsSourceAllowed(src, destination, iface, link) {
				continue
			}
			packetAddrs, ok := parseMDNSAResponseStrict(buffer[:n], host, queryID)
			if !ok || len(packetAddrs) == 0 {
				continue
			}
			if !peerAddr.IsValid() || peerAnswersAllowed(packetAddrs, peerAddr) {
				stopConn()
				_ = conn.Close()
				return packetAddrs, nil
			}
		}
		stopConn()
		_ = conn.Close()
	}
	if lastErr != nil && ctx.Err() == nil {
		return nil, lastErr
	}
	return nil, nil
}

// newMDNSQueryID returns a non-zero random 16-bit DNS transaction ID for
// legacy unicast mDNS queries (RFC 6762 §5.1 / §18.1).
func newMDNSQueryID() uint16 {
	var b [2]byte
	if _, err := rand.Read(b[:]); err == nil {
		if id := binary.BigEndian.Uint16(b[:]); id != 0 {
			return id
		}
	}
	return 1
}

// mdnsSourceAllowed validates the UDP origin of an mDNS reply:
//   - Source port must match the mDNS responder port (5353 in production, or
//     the loopback test responder's port).
//   - Source IP must be within the queried interface's IPv4 subnet when scoped
//     (never off-link, public, unspecified, multicast, or cloud metadata).
func mdnsSourceAllowed(src, destination net.Addr, iface ssdpInterface, link PeerLink) bool {
	srcUDP, ok := src.(*net.UDPAddr)
	if !ok || srcUDP == nil || srcUDP.IP == nil {
		return false
	}
	expectedPort := mdnsPort
	destLoopback := false
	if destUDP, ok := destination.(*net.UDPAddr); ok && destUDP != nil {
		if destUDP.Port > 0 {
			expectedPort = destUDP.Port
		}
		if destUDP.IP != nil && destUDP.IP.IsLoopback() {
			destLoopback = true
		}
	}
	if srcUDP.Port != expectedPort {
		return false
	}
	srcAddr, ok := netip.AddrFromSlice(srcUDP.IP.To4())
	if !ok {
		return false
	}
	srcAddr = srcAddr.Unmap().WithZone("")
	if !srcAddr.IsValid() || srcAddr.IsUnspecified() || srcAddr.IsMulticast() {
		return false
	}
	if destLoopback {
		return srcAddr.IsLoopback() && (iface.device.Index <= 0 || mdnsAddrOnInterface(srcAddr, iface))
	}
	if srcAddr.IsLoopback() || srcAddr == autoIPMetadata {
		return false
	}
	if autoIPPrefix.Contains(srcAddr) && !isAutoIPAddr(srcAddr) {
		return false
	}
	if link.AutoIP && !isAutoIPAddr(srcAddr) {
		return false
	}
	if !srcAddr.IsPrivate() && !isAutoIPAddr(srcAddr) {
		return false
	}
	return mdnsAddrOnInterface(srcAddr, iface)
}

// mdnsAddrOnInterface reports whether srcAddr belongs to one of iface's
// on-link IPv4 subnets.
func mdnsAddrOnInterface(srcAddr netip.Addr, iface ssdpInterface) bool {
	prefixes := iface.prefixes
	if len(prefixes) == 0 && iface.device.Index > 0 {
		if addrs, err := interfaceAddresses(iface.device); err == nil {
			for _, addr := range addrs {
				ipNet, ok := addr.(*net.IPNet)
				if !ok || ipNet.IP == nil {
					continue
				}
				ip4 := ipNet.IP.To4()
				if ip4 == nil {
					continue
				}
				if ones, bits := ipNet.Mask.Size(); bits == 32 && ones > 0 {
					if a4, ok := netip.AddrFromSlice(ip4); ok {
						prefixes = append(prefixes, netip.PrefixFrom(a4.Unmap(), ones).Masked())
					}
				}
			}
		}
	}
	if len(prefixes) > 0 {
		for _, prefix := range prefixes {
			if prefix.Contains(srcAddr) {
				return true
			}
		}
		return false
	}
	if iface.device.Index > 0 {
		return false
	}
	// If no scoped interface or subnet prefix is available, allow usable Auto-IP replies on an
	// Auto-IP interface (RFC 3927 is always 169.254.0.0/16), or private replies
	// when the kernel chose the interface without metadata.
	if iface.ip != [4]byte{} {
		ifaceAddr := netip.AddrFrom4(iface.ip)
		if isAutoIPAddr(ifaceAddr) {
			return isAutoIPAddr(srcAddr)
		}
		return false
	}
	return srcAddr.IsPrivate()
}

// buildMDNSQueryWithID encodes a single-question A-record query carrying the
// given transaction ID. The class carries the unicast-response bit so a
// responder answers to the query socket's ephemeral port instead of the
// multicast group (which this process cannot join without owning port 5353).
func buildMDNSQueryWithID(host string, id uint16) ([]byte, error) {
	labels, ok := parseMDNSQueryLabels(host)
	if !ok {
		return nil, errors.New("mDNS host name is not a valid .local name")
	}
	var buf bytes.Buffer
	var header [12]byte
	binary.BigEndian.PutUint16(header[0:2], id)
	binary.BigEndian.PutUint16(header[4:6], 1) // QDCOUNT = 1
	buf.Write(header[:])
	for _, label := range labels {
		buf.WriteByte(byte(len(label)))
		buf.Write(label)
	}
	buf.WriteByte(0)
	// QTYPE A, QCLASS IN with the unicast-response bit set.
	buf.Write([]byte{0, 1, 0x80, 1})
	return buf.Bytes(), nil
}

// parseMDNSQueryLabels splits a host name into wire labels and enforces RFC
// 1035 §3.1 limits: 1..63 octets per label and <=255 octets expanded wire
// length including the terminating root null octet.
func parseMDNSQueryLabels(host string) ([][]byte, bool) {
	name := strings.TrimSuffix(strings.TrimSpace(host), ".")
	if name == "" {
		return nil, false
	}
	parts := strings.Split(name, ".")
	labels := make([][]byte, 0, len(parts))
	wireLen := 1 // root null octet
	for _, part := range parts {
		if len(part) == 0 || len(part) > 63 {
			return nil, false
		}
		wireLen += 1 + len(part)
		if wireLen > 255 {
			return nil, false
		}
		labels = append(labels, []byte(part))
	}
	return labels, true
}

// parseMDNSAResponseStrict validates every section before returning any A
// records. For a legacy unicast query (RFC 6762 §6.7), the response must echo
// the nonzero transaction ID and the single matching A/IN question.
func parseMDNSAResponseStrict(packet []byte, host string, queryID uint16) ([]netip.Addr, bool) {
	wantLabels, ok := parseMDNSQueryLabels(host)
	if !ok || len(packet) < 12 || len(packet) > mdnsMaxPacketSize || queryID == 0 {
		return nil, false
	}
	respID := binary.BigEndian.Uint16(packet[0:2])
	flags := binary.BigEndian.Uint16(packet[2:4])
	if flags&0x8000 == 0 {
		return nil, false // Not a response (QR=0).
	}
	if flags&0x7800 != 0 {
		return nil, false // Non-standard OPCODE.
	}
	if flags&0x0200 != 0 {
		return nil, false // Truncated response (TC=1).
	}
	if flags&0x000f != 0 {
		return nil, false // Non-zero RCODE.
	}
	questions := int(binary.BigEndian.Uint16(packet[4:6]))
	answers := int(binary.BigEndian.Uint16(packet[6:8]))
	authorities := int(binary.BigEndian.Uint16(packet[8:10]))
	additionals := int(binary.BigEndian.Uint16(packet[10:12]))
	if respID != queryID || questions != 1 || answers+authorities+additionals > mdnsMaxTotalRecords {
		return nil, false
	}

	names := newMDNSNameReader(packet)
	qName, next, ok := names.read(12, len(packet))
	if !ok || next+4 > len(packet) {
		return nil, false
	}
	qType := binary.BigEndian.Uint16(packet[next:])
	qClass := binary.BigEndian.Uint16(packet[next+2:])
	if qType != 1 || qClass&0x7fff != 1 || !equalMDNSLabels(qName, wantLabels) {
		return nil, false
	}

	offset := next + 4
	addresses := make([]netip.Addr, 0, 2)
	for i := range answers + authorities + additionals {
		owner, next, ok := names.read(offset, len(packet))
		if !ok || next+10 > len(packet) {
			return nil, false
		}
		recordType := binary.BigEndian.Uint16(packet[next:])
		recordClass := binary.BigEndian.Uint16(packet[next+2:])
		dataLength := int(binary.BigEndian.Uint16(packet[next+8:]))
		dataStart := next + 10
		dataEnd := dataStart + dataLength
		if dataEnd > len(packet) || !names.validRecordData(recordType, dataStart, dataEnd) {
			return nil, false
		}
		if i < answers && recordType == 1 && recordClass&0x7fff == 1 && equalMDNSLabels(owner, wantLabels) {
			addresses = append(addresses, netip.AddrFrom4([4]byte(packet[dataStart:dataEnd])))
		}
		offset = dataEnd
	}

	if offset != len(packet) {
		return nil, false
	}
	return addresses, true
}

// equalMDNSLabels compares two label slices with ASCII-only case folding,
// preserving label boundaries so an embedded dot inside one label never matches
// a label separator.
func equalMDNSLabels(a, b [][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !equalFoldASCII(a[i], b[i]) {
			return false
		}
	}
	return true
}

// equalFoldASCII compares two DNS labels using RFC 1035 / RFC 4343 ASCII case
// folding ('A'..'Z' -> 'a'..'z') only.
func equalFoldASCII(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// mdnsNameReader caches expanded suffixes by wire offset. A pointer may only
// refer to a boundary registered after successfully decoding an earlier name.
type mdnsNameReader struct {
	packet   []byte
	suffixes map[int]mdnsNameSuffix
}

type mdnsNameSuffix struct {
	labels  [][]byte
	wireLen int
}

func newMDNSNameReader(packet []byte) *mdnsNameReader {
	return &mdnsNameReader{packet: packet, suffixes: make(map[int]mdnsNameSuffix)}
}

// read decodes a name contained in packet[start:limit], allowing compression
// pointers to earlier names. The expanded length includes the root octet.
func (r *mdnsNameReader) read(start, limit int) ([][]byte, int, bool) {
	return r.readName(start, limit, true)
}

// readName also registers literal label boundaries in fields whose own names
// are required to be uncompressed.
func (r *mdnsNameReader) readName(start, limit int, allowCompression bool) ([][]byte, int, bool) {
	var labels [][]byte
	literalLen := 0
	for offset := start; offset < limit; {
		length := int(r.packet[offset])
		var suffix mdnsNameSuffix
		var next int
		switch {
		case length == 0:
			suffix.wireLen = 1
			next = offset + 1
		case length <= 63:
			end := offset + 1 + length
			if end > limit || literalLen+length+2 > 255 {
				return nil, 0, false
			}
			labels = append(labels, r.packet[offset+1:end])
			literalLen += 1 + length
			offset = end
			continue
		case allowCompression && length&0xc0 == 0xc0 && offset+2 <= limit:
			pointer := int(binary.BigEndian.Uint16(r.packet[offset:]) & 0x3fff)
			var ok bool
			suffix, ok = r.suffixes[pointer]
			if !ok || pointer >= offset {
				return nil, 0, false
			}
			next = offset + 2
		default:
			return nil, 0, false
		}
		wireLen := literalLen + suffix.wireLen
		if wireLen > 255 {
			return nil, 0, false
		}
		labels = append(labels, suffix.labels...)
		r.suffixes[offset] = suffix // Root or compression pointer.
		for i, pos := 0, start; pos < offset; i++ {
			r.suffixes[pos] = mdnsNameSuffix{labels: labels[i:], wireLen: wireLen}
			size := 1 + len(labels[i])
			pos += size
			wireLen -= size
		}
		return labels, next, true
	}
	return nil, 0, false
}

func (r *mdnsNameReader) validRecordData(recordType uint16, start, end int) bool {
	switch recordType {
	case 1: // A (RFC 1035 §3.4.1)
		return end-start == 4
	case 28: // AAAA (RFC 3596 §2.2)
		return end-start == 16
	case 2, 3, 4, 5, 7, 8, 9, 12, 39: // NS, MD, MF, CNAME, MB, MG, MR, PTR, DNAME
		_, next, ok := r.read(start, end)
		return ok && next == end
	case 6: // SOA (RFC 1035 §3.3.13): mname, rname, and five 32-bit timers (20 bytes)
		_, next, ok := r.read(start, end)
		if !ok {
			return false
		}
		_, next, ok = r.read(next, end)
		return ok && end-next == 20
	case 14, 17: // MINFO (RFC 1035 §3.3.7), RP (RFC 1183 §2.2): two domain names
		_, next, ok := r.read(start, end)
		if !ok {
			return false
		}
		_, next, ok = r.read(next, end)
		return ok && next == end
	case 15, 18, 21, 36: // MX, AFSDB, RT, KX: 16-bit prefix + domain name
		if end-start < 2 {
			return false
		}
		_, next, ok := r.read(start+2, end)
		return ok && next == end
	case 26: // PX (RFC 2163 §4): 16-bit preference + map822 + mapx400
		if end-start < 2 {
			return false
		}
		_, next, ok := r.read(start+2, end)
		if !ok {
			return false
		}
		_, next, ok = r.read(next, end)
		return ok && next == end
	case 33: // SRV (RFC 2782): priority, weight, port (6 bytes) + target name
		if end-start < 6 {
			return false
		}
		_, next, ok := r.read(start+6, end)
		return ok && next == end
	case 35: // NAPTR (RFC 3403 §4.1): order, preference, flags, services, regexp, replacement name
		if end-start < 4 {
			return false
		}
		next := start + 4
		// flags: ASCII alphanumeric characters only ([0-9A-Za-z]).
		if next >= end {
			return false
		}
		flagsLen := int(r.packet[next])
		flagsStart := next + 1
		next = flagsStart + flagsLen
		if next > end {
			return false
		}
		for _, b := range r.packet[flagsStart:next] {
			if !isASCIIAlphanumeric(b) {
				return false
			}
		}
		// services: opaque <character-string>.
		if next >= end {
			return false
		}
		next += 1 + int(r.packet[next])
		if next > end {
			return false
		}
		// regexp: opaque <character-string>, mutually exclusive with non-root replacement.
		if next >= end {
			return false
		}
		regexpLen := int(r.packet[next])
		next += 1 + regexpLen
		if next > end {
			return false
		}
		labels, next, ok := r.readName(next, end, false)
		if !ok || next != end {
			return false
		}
		if regexpLen > 0 && len(labels) > 0 {
			return false
		}
		return true
	case 16: // TXT (RFC 1035 §3.3.14)
		if start == end {
			return false
		}
		for start < end {
			start += 1 + int(r.packet[start])
		}
		return start == end
	case 47: // NSEC (RFC 4034 §4.1 / RFC 6762 §6.1)
		_, next, ok := r.read(start, end)
		return ok && validMDNSNSECBitmap(r.packet[next:end])
	default:
		return true
	}
}

func isASCIIAlphanumeric(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

// validMDNSNSECBitmap validates the ordered, minimally encoded bitmap windows
// in RFC 4034 §4.1.2, including the single-window form in RFC 6762 §6.1.
func validMDNSNSECBitmap(bitmap []byte) bool {
	if len(bitmap) == 0 {
		return false
	}
	previousWindow := -1
	for len(bitmap) >= 2 {
		window, count := int(bitmap[0]), int(bitmap[1])
		if window <= previousWindow || count < 1 || count > 32 || count > len(bitmap)-2 ||
			bitmap[1+count] == 0 {
			return false
		}
		previousWindow = window
		bitmap = bitmap[2+count:]
	}
	return len(bitmap) == 0
}
