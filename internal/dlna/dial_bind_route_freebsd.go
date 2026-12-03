//go:build freebsd

package dlna

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// freeBSDNetFIBs reports how many routing tables (FIBs) the host exposes.
// net.fibs is present on every supported FreeBSD release.
func freeBSDNetFIBs() (int, error) {
	fibs, err := unix.SysctlUint32("net.fibs")
	if err != nil {
		return 0, fmt.Errorf("freebsd egress: read net.fibs: %w", err)
	}
	if fibs == 0 {
		return 0, fmt.Errorf("freebsd egress: net.fibs reports no routing tables")
	}
	return int(fibs), nil
}

// freeBSDRouteEgress asks the kernel routing socket which interface index the
// route for dst egresses in FIB fib (RTM_GET with SO_SETFIB selecting the
// routing table). FIB 0 is selected explicitly: a process may run on a
// non-zero default FIB, so omitting the option would query the wrong table.
// Every request carries a fresh sequence number and replies are matched on both
// pid and sequence number, because the routing socket is shared host-wide and
// carries replies to other queries. The reply's rtm_index names the interface;
// when the kernel leaves it unset, the RTA_IFP sockaddr_dl carries the same
// index.
func freeBSDRouteEgress(fib int, dst netip.Addr) (int, error) {
	fd, err := unix.Socket(unix.AF_ROUTE, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.AF_UNSPEC)
	if err != nil {
		return 0, fmt.Errorf("freebsd egress: open routing socket: %w", err)
	}
	defer unix.Close(fd)
	if err := freeBSDRouteSelectFIB(fib, func() error {
		return unix.SetsockoptInt(fd, unix.SOL_SOCKET, freeBSDSOFIB, fib)
	}); err != nil {
		return 0, fmt.Errorf("freebsd egress: select FIB %d on routing socket: %w", fib, err)
	}
	seq := nextFreeBSDRouteRequestSeq()
	pid := int32(os.Getpid())
	request, err := buildFreeBSDRouteRequest(dst, seq)
	if err != nil {
		return 0, err
	}
	if _, err := unix.Write(fd, request); err != nil {
		return 0, fmt.Errorf("freebsd egress: route query for %s: %w", dst, err)
	}
	return readFreeBSDRouteReply(fd, fib, dst, pid, seq, 2*time.Second, time.Now, unix.SetsockoptTimeval, unix.Read)
}

func readFreeBSDRouteReply(
	fd, fib int,
	dst netip.Addr,
	pid, seq int32,
	budget time.Duration,
	nowFn func() time.Time,
	setTimeval func(fd, level, opt int, tv *unix.Timeval) error,
	readFn func(fd int, p []byte) (int, error),
) (int, error) {
	deadline := nowFn().Add(budget)
	buffer := make([]byte, 1024)
	for {
		remaining := deadline.Sub(nowFn())
		if remaining <= 0 {
			return 0, fmt.Errorf("freebsd egress: route lookup for %s in FIB %d timed out", dst, fib)
		}
		tv := unix.NsecToTimeval(remaining.Nanoseconds())
		if tv.Sec == 0 && tv.Usec == 0 {
			tv.Usec = 1
		}
		if err := setTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
			return 0, fmt.Errorf("freebsd egress: set routing socket timeout: %w", err)
		}
		n, err := readFn(fd, buffer)
		if !nowFn().Before(deadline) {
			return 0, fmt.Errorf("freebsd egress: route lookup for %s in FIB %d timed out", dst, fib)
		}
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return 0, fmt.Errorf("freebsd egress: route reply for %s in FIB %d: %w", dst, fib, err)
		}
		if n < unix.SizeofRtMsghdr {
			continue
		}
		header := (*unix.RtMsghdr)(unsafe.Pointer(&buffer[0]))
		// Skip replies to other processes and to superseded queries of ours.
		if !freeBSDRouteReplyMatches(header.Version, header.Type, header.Pid, header.Seq, pid, seq) {
			continue
		}
		if header.Errno != 0 {
			return 0, fmt.Errorf("freebsd egress: route lookup for %s in FIB %d failed with errno %d", dst, fib, header.Errno)
		}
		if header.Index > 0 {
			return int(header.Index), nil
		}
		if index, ok := freeBSDRouteIFPIndex(buffer[:n], header); ok {
			return index, nil
		}
		return 0, fmt.Errorf("freebsd egress: route lookup for %s in FIB %d named no interface", dst, fib)
	}
}

// buildFreeBSDRouteRequest encodes an RTM_GET request for dst with the given
// sequence number. The destination port is irrelevant to routing.
func buildFreeBSDRouteRequest(dst netip.Addr, seq int32) ([]byte, error) {
	dst = dst.Unmap().WithZone("")
	var sockaddr []byte
	switch {
	case dst.Is4():
		sa := unix.RawSockaddrInet4{Len: unix.SizeofSockaddrInet4, Family: unix.AF_INET}
		sa.Addr = dst.As4()
		sockaddr = append(sockaddr, unsafe.Slice((*byte)(unsafe.Pointer(&sa)), unix.SizeofSockaddrInet4)...)
	case dst.Is6():
		sa := unix.RawSockaddrInet6{Len: unix.SizeofSockaddrInet6, Family: unix.AF_INET6}
		sa.Addr = dst.As16()
		sockaddr = append(sockaddr, unsafe.Slice((*byte)(unsafe.Pointer(&sa)), unix.SizeofSockaddrInet6)...)
	default:
		return nil, fmt.Errorf("freebsd egress: unsupported destination family for %s", dst)
	}
	if padded := freeBSDSockaddrStride(len(sockaddr)); padded > len(sockaddr) {
		sockaddr = append(sockaddr, make([]byte, padded-len(sockaddr))...)
	}
	header := unix.RtMsghdr{
		Msglen:  uint16(unix.SizeofRtMsghdr + len(sockaddr)),
		Version: unix.RTM_VERSION,
		Type:    unix.RTM_GET,
		Addrs:   unix.RTA_DST,
		Pid:     int32(os.Getpid()),
		Seq:     seq,
	}
	request := make([]byte, 0, unix.SizeofRtMsghdr+len(sockaddr))
	request = append(request, unsafe.Slice((*byte)(unsafe.Pointer(&header)), unix.SizeofRtMsghdr)...)
	return append(request, sockaddr...), nil
}

// freeBSDRouteCandidates returns every interface index an eligible next hop
// for dst in FIB fib can use. A destination-only RTM_GET reports only the first
// next hop of an equal-cost multipath route, and the flow hash can then choose
// another; the routing-table dump emits one record per next hop, so it is the
// authority for proving that all next hops use the pinned interface.
func freeBSDRouteCandidates(fib int, dst netip.Addr) ([]int, error) {
	dst = dst.Unmap().WithZone("")
	if !dst.IsValid() {
		return nil, fmt.Errorf("freebsd egress: destination address is unknown")
	}
	dump, err := freeBSDRouteDump(fib, dst)
	if err != nil {
		return nil, err
	}
	return freeBSDRouteDumpCandidates(dump, dst)
}

// freeBSDRouteDump fetches the NET_RT_DUMP routing information base for one FIB
// and address family. The seventh MIB element selects the FIB (netstat uses the
// same layout). A table that grows between the sizing and fetch calls is
// retried a bounded number of times; anything else fails closed.
func freeBSDRouteDump(fib int, dst netip.Addr) ([]byte, error) {
	af := int32(unix.AF_INET)
	if dst.Is6() {
		af = unix.AF_INET6
	}
	mib := [7]int32{unix.CTL_NET, unix.AF_ROUTE, 0, af, unix.NET_RT_DUMP, 0, int32(fib)}
	for attempt := 0; attempt < 4; attempt++ {
		var size uintptr
		if errno := freeBSDSysctl(mib[:], nil, &size); errno != 0 {
			return nil, fmt.Errorf("freebsd egress: size routing table %d: %w", fib, errno)
		}
		if size == 0 {
			return nil, fmt.Errorf("freebsd egress: routing table %d is empty", fib)
		}
		buffer := make([]byte, size)
		length := size
		if errno := freeBSDSysctl(mib[:], unsafe.Pointer(&buffer[0]), &length); errno != 0 {
			if errno == unix.ENOMEM && attempt < 3 {
				continue
			}
			return nil, fmt.Errorf("freebsd egress: dump routing table %d: %w", fib, errno)
		}
		if length > uintptr(len(buffer)) {
			return nil, fmt.Errorf("freebsd egress: routing table %d returned %d bytes into %d", fib, length, len(buffer))
		}
		return buffer[:length], nil
	}
	return nil, fmt.Errorf("freebsd egress: routing table %d kept growing during the dump", fib)
}

// freeBSDSysctl performs one raw __sysctl call with the given MIB.
func freeBSDSysctl(mib []int32, old unsafe.Pointer, oldlen *uintptr) unix.Errno {
	_, _, errno := unix.Syscall6(unix.SYS___SYSCTL,
		uintptr(unsafe.Pointer(&mib[0])), uintptr(len(mib)),
		uintptr(old), uintptr(unsafe.Pointer(oldlen)), 0, 0)
	return errno
}

// freeBSDRouteDumpCandidates selects the most specific route prefix that
// contains dst and collects the interface index of every route record for that
// prefix. Duplicate records on the same interface are harmless; any record
// without an interface is recorded as 0 so the policy fails closed.
func freeBSDRouteDumpCandidates(dump []byte, dst netip.Addr) ([]int, error) {
	bestBits := -1
	var candidates []int
	for offset := 0; offset < len(dump); {
		if offset+unix.SizeofRtMsghdr > len(dump) {
			return nil, fmt.Errorf("freebsd egress: truncated routing table record at offset %d", offset)
		}
		header := (*unix.RtMsghdr)(unsafe.Pointer(&dump[offset]))
		length := int(header.Msglen)
		if length < unix.SizeofRtMsghdr || offset+length > len(dump) {
			return nil, fmt.Errorf("freebsd egress: malformed routing table record length %d at offset %d", length, offset)
		}
		record := dump[offset : offset+length]
		offset += length
		if header.Version != unix.RTM_VERSION || header.Type != unix.RTM_GET || header.Flags&unix.RTF_UP == 0 {
			continue
		}
		route, err := parseFreeBSDRouteRecord(record, header)
		if err != nil {
			return nil, err
		}
		bits, matches, err := freeBSDRouteMatches(route, header.Flags, dst)
		if err != nil {
			return nil, err
		}
		if !matches {
			continue
		}
		switch {
		case bits > bestBits:
			bestBits = bits
			candidates = append(candidates[:0], route.ifIndex)
		case bits == bestBits:
			candidates = append(candidates, route.ifIndex)
		}
	}
	if bestBits < 0 {
		return nil, fmt.Errorf("freebsd egress: routing table has no route for %s", dst)
	}
	return candidates, nil
}

// freeBSDRouteRecord is the decoded address set of one routing-table record.
type freeBSDRouteRecord struct {
	dst       netip.Addr
	mask      netip.Addr
	hasMask   bool
	maskEmpty bool
	ifIndex   int
}

// freeBSDSockaddrStride returns FreeBSD's SA_SIZE(sa) alignment stride:
// zero-length entries occupy sizeof(long), and non-zero entries round up to a
// multiple of sizeof(long).
func freeBSDSockaddrStride(length int) int {
	align := int(unsafe.Sizeof(uintptr(0)))
	if length <= 0 {
		return align
	}
	return 1 + ((length - 1) | (align - 1))
}

// parseFreeBSDRouteRecord decodes the RTA_DST, RTA_NETMASK, and RTA_IFP
// sockaddrs of one route record. rtm_index is used when RTA_IFP is absent.
// Each sockaddr slot advances by FreeBSD's SA_SIZE stride, including
// zero-length entries.
func parseFreeBSDRouteRecord(record []byte, header *unix.RtMsghdr) (freeBSDRouteRecord, error) {
	var route freeBSDRouteRecord
	offset := unix.SizeofRtMsghdr
	for bit := 0; bit < unix.RTAX_MAX; bit++ {
		if header.Addrs&(int32(1)<<uint(bit)) == 0 {
			continue
		}
		if offset+1 > len(record) {
			return route, fmt.Errorf("freebsd egress: truncated route address at bit %d", bit)
		}
		length := int(record[offset])
		stride := freeBSDSockaddrStride(length)
		if offset+stride > len(record) {
			return route, fmt.Errorf("freebsd egress: truncated route address span %d (len %d) at bit %d", stride, length, bit)
		}
		if length == 0 {
			if bit == unix.RTAX_NETMASK {
				route.hasMask = true
				route.maskEmpty = true
			}
			offset += stride
			continue
		}
		if length < 2 {
			return route, fmt.Errorf("freebsd egress: invalid route address length %d at bit %d", length, bit)
		}
		raw := record[offset : offset+length]
		sa := (*unix.RawSockaddr)(unsafe.Pointer(&raw[0]))
		switch bit {
		case unix.RTAX_DST:
			route.dst = freeBSDSockaddrAddr(raw)
		case unix.RTAX_NETMASK:
			route.hasMask = true
			mask, empty, err := freeBSDNetmaskAddr(raw, route.dst)
			if err != nil {
				return route, err
			}
			route.mask = mask
			route.maskEmpty = empty
		case unix.RTAX_IFP:
			if sa.Family == unix.AF_LINK && length >= unix.SizeofSockaddrDatalink {
				link := (*unix.RawSockaddrDatalink)(unsafe.Pointer(&raw[0]))
				if link.Index > 0 {
					route.ifIndex = int(link.Index)
				}
			}
		}
		offset += stride
	}
	if route.ifIndex == 0 && header.Index > 0 {
		route.ifIndex = int(header.Index)
	}
	return route, nil
}

// freeBSDNetmaskAddr decodes an RTA_NETMASK sockaddr, supporting both full
// AF_INET/AF_INET6 sockaddrs and FreeBSD's trailing-zero-trimmed netmask form.
// Truncated or unknown-family masks fail closed instead of collapsing to /0.
func freeBSDNetmaskAddr(raw []byte, dst netip.Addr) (netip.Addr, bool, error) {
	if len(raw) < 2 {
		return netip.Addr{}, false, fmt.Errorf("freebsd egress: truncated route netmask length %d", len(raw))
	}
	sa := (*unix.RawSockaddr)(unsafe.Pointer(&raw[0]))
	switch sa.Family {
	case unix.AF_INET:
		if len(raw) < 4 {
			return netip.Addr{}, false, fmt.Errorf("freebsd egress: truncated IPv4 route netmask length %d", len(raw))
		}
		var b [4]byte
		copy(b[:], raw[4:min(len(raw), 8)])
		return netip.AddrFrom4(b), false, nil
	case unix.AF_INET6:
		if len(raw) < 8 {
			return netip.Addr{}, false, fmt.Errorf("freebsd egress: truncated IPv6 route netmask length %d", len(raw))
		}
		var b [16]byte
		copy(b[:], raw[8:min(len(raw), 24)])
		return netip.AddrFrom16(b), false, nil
	case unix.AF_UNSPEC:
		if dst.IsValid() && dst.Is4() && len(raw) >= 4 {
			var b [4]byte
			copy(b[:], raw[4:min(len(raw), 8)])
			return netip.AddrFrom4(b), false, nil
		}
		if dst.IsValid() && dst.Is6() && len(raw) >= 8 {
			var b [16]byte
			copy(b[:], raw[8:min(len(raw), 24)])
			return netip.AddrFrom16(b), false, nil
		}
		return netip.Addr{}, false, fmt.Errorf("freebsd egress: undecodable AF_UNSPEC route netmask length %d", len(raw))
	default:
		return netip.Addr{}, false, fmt.Errorf("freebsd egress: unsupported route netmask family %d", sa.Family)
	}
}

// freeBSDSockaddrAddr extracts an IPv4 or IPv6 address from a raw sockaddr.
func freeBSDSockaddrAddr(raw []byte) netip.Addr {
	if len(raw) < 2 {
		return netip.Addr{}
	}
	sa := (*unix.RawSockaddr)(unsafe.Pointer(&raw[0]))
	switch sa.Family {
	case unix.AF_INET:
		if len(raw) < unix.SizeofSockaddrInet4 {
			return netip.Addr{}
		}
		inet := (*unix.RawSockaddrInet4)(unsafe.Pointer(&raw[0]))
		return netip.AddrFrom4(inet.Addr)
	case unix.AF_INET6:
		if len(raw) < unix.SizeofSockaddrInet6 {
			return netip.Addr{}
		}
		inet6 := (*unix.RawSockaddrInet6)(unsafe.Pointer(&raw[0]))
		return netip.AddrFrom16(inet6.Addr)
	}
	return netip.Addr{}
}

// freeBSDRouteMatches reports the prefix length of one route record and whether
// that prefix contains dst. A missing destination is the unspecified address
// (a default route); a missing netmask is a host route when RTF_HOST is set,
// otherwise the default prefix. Undecodable, family-mismatched, or
// non-contiguous netmasks fail closed.
func freeBSDRouteMatches(route freeBSDRouteRecord, flags int32, dst netip.Addr) (int, bool, error) {
	bits := 0
	switch {
	case route.hasMask:
		if !route.maskEmpty {
			if !route.mask.IsValid() {
				return 0, false, fmt.Errorf("freebsd egress: undecodable route netmask")
			}
			expected4 := dst.Is4()
			if route.dst.IsValid() {
				expected4 = route.dst.Is4()
			}
			if route.mask.Is4() != expected4 {
				return 0, false, fmt.Errorf("freebsd egress: route netmask %s family mismatch", route.mask)
			}
			var err error
			bits, err = freeBSDPrefixBits(route.mask)
			if err != nil {
				return 0, false, err
			}
		}
	case flags&unix.RTF_HOST != 0:
		bits = dst.BitLen()
	}
	addr := route.dst
	if !addr.IsValid() {
		if bits > 0 {
			return 0, false, nil
		}
		if dst.Is4() {
			addr = netip.IPv4Unspecified()
		} else {
			addr = netip.IPv6Unspecified()
		}
	}
	if addr.Is4() != dst.Is4() || bits > addr.BitLen() {
		return 0, false, nil
	}
	prefix := netip.PrefixFrom(addr, bits).Masked()
	return bits, prefix.Contains(dst), nil
}

// freeBSDPrefixBits counts the leading one bits of a route netmask and rejects
// a non-contiguous mask.
func freeBSDPrefixBits(mask netip.Addr) (int, error) {
	bits := 0
	zeroSeen := false
	for _, b := range mask.AsSlice() {
		for shift := 7; shift >= 0; shift-- {
			if b&(1<<uint(shift)) != 0 {
				if zeroSeen {
					return 0, fmt.Errorf("freebsd egress: route netmask %s is not contiguous", mask)
				}
				bits++
				continue
			}
			zeroSeen = true
		}
	}
	return bits, nil
}

// freeBSDRouteIFPIndex extracts the interface index from the RTA_IFP
// sockaddr_dl of an RTM_GET reply.
func freeBSDRouteIFPIndex(message []byte, header *unix.RtMsghdr) (int, bool) {
	offset := unix.SizeofRtMsghdr
	for bit := 0; bit < 32; bit++ {
		if header.Addrs&(int32(1)<<uint(bit)) == 0 {
			continue
		}
		if offset+1 > len(message) {
			return 0, false
		}
		length := int(message[offset])
		stride := freeBSDSockaddrStride(length)
		if offset+stride > len(message) {
			return 0, false
		}
		if length == 0 {
			offset += stride
			continue
		}
		if length < 2 {
			return 0, false
		}
		sa := (*unix.RawSockaddr)(unsafe.Pointer(&message[offset]))
		if bit == unix.RTAX_IFP && sa.Family == unix.AF_LINK && length >= unix.SizeofSockaddrDatalink {
			link := (*unix.RawSockaddrDatalink)(unsafe.Pointer(&message[offset]))
			if int(link.Index) > 0 {
				return int(link.Index), true
			}
		}
		offset += stride
	}
	return 0, false
}
