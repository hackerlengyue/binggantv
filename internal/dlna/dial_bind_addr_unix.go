//go:build unix

package dlna

import (
	"fmt"
	"net"
	"net/netip"
	"syscall"
)

// bindDialerToInterfaceAddresses pins every connection opened by dialer to the
// interface described by device and addrs by binding the socket's source to an
// address assigned to that interface. Platforms without a per-socket interface
// option (FreeBSD) use this: the kernel routes a connection opened with a
// source address through the interface that owns that address, and no root
// privilege is required. When the dialer already carries a source address (the
// peer link's local address), it must belong to the interface and net's own
// bind is left in place. Otherwise the source is selected for the socket's
// family inside the Control callback and bound before connect. Binding fails
// closed when the interface carries no address of the dialed family or the
// requested source belongs to a different interface.
func bindDialerToInterfaceAddresses(dialer *net.Dialer, device net.Interface, addrs []net.Addr) {
	deviceName := device.Name
	if deviceName == "" {
		deviceName = fmt.Sprintf("index %d", device.Index)
	}
	previous := dialer.Control
	// Resolve a wildcard LocalAddr to a concrete interface address before the
	// Control callback is installed. net.Dialer binds LocalAddr itself after
	// Control returns, so a second bind inside Control would fail with EINVAL.
	// When LocalAddr has an empty IP (e.g. &net.TCPAddr{Port: p}), its address
	// family is unknown until Dial knows the destination; capture the requested
	// port and clear LocalAddr so Control performs the single family-matched
	// bind.
	resolveWildcardDialerSource(dialer, device, addrs)
	localPort := extractEmptyIPLocalPort(dialer)
	dialer.Control = func(network, address string, raw syscall.RawConn) error {
		if previous != nil {
			if err := previous(network, address, raw); err != nil {
				return err
			}
		}
		if pinned := dialerLocalIP(dialer); pinned.IsValid() {
			if !interfaceCarriesAddr(addrs, pinned) {
				return fmt.Errorf("peer dial source %s does not belong to egress interface %q", pinned, deviceName)
			}
			return nil
		}
		remote := parseDialControlAddr(address)
		ipv6 := ipv6SocketNetwork(network)
		if remote.IsValid() {
			ipv6 = !remote.Is4()
		}
		source, ok := interfaceSourceAddr(addrs, remote, ipv6)
		if !ok {
			family := "IPv4"
			if ipv6 {
				family = "IPv6"
			}
			return fmt.Errorf("bind peer dialer to interface %q: no %s address on the interface", deviceName, family)
		}
		var bindErr error
		if err := raw.Control(func(fd uintptr) {
			bindErr = syscall.Bind(int(fd), sockaddrForSourcePort(source, device.Index, localPort))
		}); err != nil {
			return err
		}
		if bindErr != nil {
			return fmt.Errorf("bind peer dialer to interface %q (%s): %w", deviceName, source, bindErr)
		}
		return nil
	}
}

// dialerLocalIP returns the source address a dialer is already pinned to, or
// the zero Addr when it has none (or only a port).
func dialerLocalIP(dialer *net.Dialer) netip.Addr {
	switch local := dialer.LocalAddr.(type) {
	case *net.TCPAddr:
		return netipAddrFromIP(local.IP)
	case *net.UDPAddr:
		return netipAddrFromIP(local.IP)
	case *net.IPAddr:
		return netipAddrFromIP(local.IP)
	}
	return netip.Addr{}
}

// resolveWildcardDialerSource rewrites a dialer LocalAddr whose IP is the
// unspecified wildcard (0.0.0.0 or ::) to a concrete address assigned to the
// egress interface, preserving the requested port and any IPv6 zone. The dialer
// then performs one bind in net's socket setup; the Control callback no longer
// binds a second time, which would fail with EINVAL on FreeBSD.
func resolveWildcardDialerSource(dialer *net.Dialer, device net.Interface, addrs []net.Addr) {
	switch local := dialer.LocalAddr.(type) {
	case *net.TCPAddr:
		if local == nil {
			return
		}
		source, zone, ok := wildcardInterfaceSource(local.IP, local.Zone, device, addrs)
		if !ok {
			return
		}
		dialer.LocalAddr = &net.TCPAddr{IP: net.IP(source.AsSlice()), Port: local.Port, Zone: zone}
	case *net.UDPAddr:
		if local == nil {
			return
		}
		source, zone, ok := wildcardInterfaceSource(local.IP, local.Zone, device, addrs)
		if !ok {
			return
		}
		dialer.LocalAddr = &net.UDPAddr{IP: net.IP(source.AsSlice()), Port: local.Port, Zone: zone}
	case *net.IPAddr:
		if local == nil {
			return
		}
		source, zone, ok := wildcardInterfaceSource(local.IP, local.Zone, device, addrs)
		if !ok {
			return
		}
		dialer.LocalAddr = &net.IPAddr{IP: net.IP(source.AsSlice()), Zone: zone}
	}
}

// wildcardInterfaceSource selects the interface address that replaces a
// wildcard LocalAddr IP. It reports false for a concrete IP, an empty IP, or an
// interface with no address of the wildcard's family.
func wildcardInterfaceSource(ip net.IP, zone string, device net.Interface, addrs []net.Addr) (netip.Addr, string, bool) {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}, "", false
	}
	addr = addr.Unmap()
	if !addr.IsUnspecified() {
		return netip.Addr{}, "", false
	}
	source, found := interfaceSourceAddr(addrs, netip.Addr{}, addr.Is6())
	if !found {
		return netip.Addr{}, "", false
	}
	if !source.Is6() {
		zone = ""
	} else if source.IsLinkLocalUnicast() && zone == "" {
		zone = device.Name
	}
	return source, zone, true
}

// netipAddrFromIP converts a net.IP to an unmapped netip.Addr, rejecting
// unspecified and unparsable addresses.
func netipAddrFromIP(ip net.IP) netip.Addr {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}
	}
	addr = addr.Unmap()
	if addr.IsUnspecified() {
		return netip.Addr{}
	}
	return addr
}

// addressIPAndMask extracts the IP and optional subnet mask from an interface
// address.
func addressIPAndMask(addr net.Addr) (net.IP, net.IPMask, bool) {
	switch a := addr.(type) {
	case *net.IPNet:
		return a.IP, a.Mask, true
	case *net.IPAddr:
		return a.IP, nil, true
	}
	return nil, nil, false
}

// interfaceSourceAddr selects the address assigned to an interface that should
// be bound as the source of a dial to remote: the most specific address whose
// prefix contains remote, or the first address of the remote's family when the
// interface carries no matching subnet. ok is false when the interface has no
// address of that family.
func interfaceSourceAddr(addrs []net.Addr, remote netip.Addr, ipv6 bool) (netip.Addr, bool) {
	remote = remote.Unmap().WithZone("")
	var best netip.Prefix
	var fallback netip.Addr
	for _, addr := range addrs {
		ip, mask, ok := addressIPAndMask(addr)
		if !ok {
			continue
		}
		candidate := netipAddrFromIP(ip)
		if !candidate.IsValid() || candidate.Is6() != ipv6 {
			continue
		}
		if !fallback.IsValid() {
			fallback = candidate
		}
		if remote.IsValid() && remote == candidate {
			return candidate, true
		}
		if !remote.IsValid() || mask == nil {
			continue
		}
		ones, bits := mask.Size()
		if bits != 32 && bits != 128 {
			continue
		}
		prefix := netip.PrefixFrom(candidate, ones)
		if prefix.Contains(remote) && (!best.IsValid() || ones > best.Bits()) {
			best = prefix
		}
	}
	if best.IsValid() {
		return best.Addr(), true
	}
	return fallback, fallback.IsValid()
}

// interfaceCarriesAddr reports whether want is one of the addresses assigned
// to the interface.
func interfaceCarriesAddr(addrs []net.Addr, want netip.Addr) bool {
	want = want.Unmap().WithZone("")
	if !want.IsValid() {
		return false
	}
	for _, addr := range addrs {
		ip, _, ok := addressIPAndMask(addr)
		if !ok {
			continue
		}
		if candidate := netipAddrFromIP(ip); candidate.IsValid() && candidate == want {
			return true
		}
	}
	return false
}

// parseDialControlAddr parses the remote address string a dialer's Control
// callback receives ("192.168.1.20:554", "[fe80::1%en0]:554").
func parseDialControlAddr(address string) netip.Addr {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return netip.Addr{}
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	return addr.Unmap()
}

// extractEmptyIPLocalPort captures the port from a LocalAddr whose IP is empty
// (such as &net.TCPAddr{Port: p}) and clears dialer.LocalAddr so net.Dialer
// does not issue a second bind after Control binds the family-matched interface
// address.
func extractEmptyIPLocalPort(dialer *net.Dialer) int {
	switch local := dialer.LocalAddr.(type) {
	case *net.TCPAddr:
		if local != nil && len(local.IP) == 0 {
			port := local.Port
			dialer.LocalAddr = nil
			return port
		}
	case *net.UDPAddr:
		if local != nil && len(local.IP) == 0 {
			port := local.Port
			dialer.LocalAddr = nil
			return port
		}
	case *net.IPAddr:
		if local != nil && len(local.IP) == 0 {
			dialer.LocalAddr = nil
			return 0
		}
	}
	return 0
}

// sockaddrForSource builds a bind address for source, scoping link-local IPv6
// addresses to the interface index.
func sockaddrForSource(source netip.Addr, ifIndex int) syscall.Sockaddr {
	return sockaddrForSourcePort(source, ifIndex, 0)
}

// sockaddrForSourcePort builds a bind address for source and port, scoping
// link-local IPv6 addresses to the interface index.
func sockaddrForSourcePort(source netip.Addr, ifIndex, port int) syscall.Sockaddr {
	source = source.Unmap()
	if source.Is4() {
		return &syscall.SockaddrInet4{Port: port, Addr: source.As4()}
	}
	sockaddr := &syscall.SockaddrInet6{Port: port}
	if source.IsLinkLocalUnicast() {
		sockaddr.ZoneId = uint32(ifIndex)
	}
	ip6 := source.As16()
	copy(sockaddr.Addr[:], ip6[:])
	return sockaddr
}
