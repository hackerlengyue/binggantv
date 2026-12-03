package netx

import (
	"net"
	"net/netip"
	"strings"
)

// NetworkStatus represents detected host network IP stack capability (APTV Ch. 6.5 & 14.1).
type NetworkStatus string

const (
	StatusChecking             NetworkStatus = "checking"
	StatusOffline              NetworkStatus = "offline"
	StatusWaitingForConnection NetworkStatus = "waitingForConnection"
	StatusIPv4Only             NetworkStatus = "ipv4Only"
	StatusIPv6Only             NetworkStatus = "ipv6Only"
	StatusDualStack            NetworkStatus = "dualStack"
	StatusUnknown              NetworkStatus = "unknown"
)

// DisplayName returns the localized Chinese label for Settings -> Advanced -> Network.
func (s NetworkStatus) DisplayName() string {
	switch s {
	case StatusChecking:
		return "检测中"
	case StatusOffline:
		return "网络不可用"
	case StatusWaitingForConnection:
		return "等待网络连接"
	case StatusIPv4Only:
		return "仅 IPv4"
	case StatusIPv6Only:
		return "仅 IPv6"
	case StatusDualStack:
		return "IPv4 / IPv6 双栈"
	default:
		return "未知"
	}
}

// DetectNetworkStatus inspects active non-loopback network interfaces to classify
// IPv4 / IPv6 / dual-stack / offline reachability.
func DetectNetworkStatus() NetworkStatus {
	ifaces, err := net.Interfaces()
	if err != nil {
		return StatusUnknown
	}
	snapshots := make([]networkInterfaceSnapshot, 0, len(ifaces))
	for _, iface := range ifaces {
		snapshot := networkInterfaceSnapshot{Name: iface.Name, Flags: iface.Flags}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil {
				continue
			}
			addr, ok := netip.AddrFromSlice(ip)
			if !ok {
				continue
			}
			snapshot.Addrs = append(snapshot.Addrs, addr.Unmap())
		}
		snapshots = append(snapshots, snapshot)
	}
	return networkStatusFromSnapshots(snapshots)
}

// networkInterfaceSnapshot is one host interface reduced to plain values so the
// status classifier can be table-tested without depending on host adapters.
type networkInterfaceSnapshot struct {
	Name  string
	Flags net.Flags
	Addrs []netip.Addr
}

// hostOnlyInterfacePrefixes lists adapters that exist only inside the host:
// container bridges, VM switches, and Apple peer-to-peer/low-latency links.
// They stay up and carry addresses even when the machine has no real network
// path, so counting them would report connectivity that LAN peers cannot
// actually reach. VPN tunnels are deliberately absent: a VPN can be the host's
// only working route.
var hostOnlyInterfacePrefixes = []string{
	"docker", "br-", "vmnet", "vboxnet", "virbr", "veth", "awdl", "llw", "vethernet",
}

// isHostOnlyNetworkInterface reports whether an adapter is a host-only
// container/VM/peer-to-peer bridge rather than a real network path.
func isHostOnlyNetworkInterface(name string) bool {
	return hasAnyPrefix(name, hostOnlyInterfacePrefixes)
}

// networkStatusFromSnapshots classifies interface snapshots. Down, loopback,
// and host-only bridges are ignored; so are non-unicast addresses (multicast,
// link-local, unspecified, loopback). IPv6 ULA addresses (fc00::/7) do not set
// the IPv6 indicator because they are not publicly routable — a host with only
// a ULA address is not an "IPv6 only" network for playback purposes.
func networkStatusFromSnapshots(ifaces []networkInterfaceSnapshot) NetworkStatus {
	var hasV4, hasV6 bool
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if isHostOnlyNetworkInterface(iface.Name) {
			continue
		}
		for _, addr := range iface.Addrs {
			addr = addr.Unmap()
			if !addr.IsValid() || addr.IsLoopback() || addr.IsUnspecified() ||
				addr.IsLinkLocalUnicast() || addr.IsMulticast() {
				continue
			}
			switch {
			case addr.Is4():
				hasV4 = true
			case addr.Is6():
				if addr.IsPrivate() {
					// fc00::/7 unique-local: not a public IPv6 path.
					continue
				}
				hasV6 = true
			}
		}
	}
	switch {
	case hasV4 && hasV6:
		return StatusDualStack
	case hasV4:
		return StatusIPv4Only
	case hasV6:
		return StatusIPv6Only
	default:
		return StatusOffline
	}
}

// LocalLANIPv4 returns the best non-loopback private/routable IPv4 address for LAN services
// (DLNA Enhanced Cast relay, LAN upload, DLNA receiver), falling back to "127.0.0.1".
//
// Down, loopback and point-to-point interfaces are dropped before selection so VPN
// tunnels never leak into LAN advertisements; interfaces are ranked by
// selectLocalLANIPv4, which prefers a physical LAN adapter over VM/container bridges.
func LocalLANIPv4() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "127.0.0.1"
	}
	var candidates []lanCandidate
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 ||
			iface.Flags&net.FlagLoopback != 0 ||
			iface.Flags&net.FlagPointToPoint != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil {
				continue
			}
			candidates = append(candidates, lanCandidate{
				Interface: iface.Name,
				Flags:     iface.Flags,
				Addr:      ip,
			})
		}
	}
	return selectLocalLANIPv4(candidates)
}

// lanCandidate is one interface address observed by LocalLANIPv4. Keeping the
// selection logic on plain values makes it testable without touching host
// interfaces.
type lanCandidate struct {
	Interface string
	Flags     net.Flags
	Addr      net.IP
}

// Candidate preference ranks, best (lowest) first.
const (
	// rankPrimaryPrivate is a physical LAN adapter (en*/eth*/wlan*) with
	// multicast support and an RFC 1918 address.
	rankPrimaryPrivate = iota + 1
	// rankNonVirtualPrivate is any other non-virtual adapter with an RFC 1918 address.
	rankNonVirtualPrivate
	// rankPrimaryPublic is a physical LAN adapter with a public address.
	rankPrimaryPublic
	// rankNonVirtualPublic is any other non-virtual adapter with a public address.
	rankNonVirtualPublic
	// rankVirtualPrivate is a bridge/VM/container adapter with an RFC 1918 address.
	rankVirtualPrivate
	// rankVirtualPublic is a bridge/VM/container adapter with a public address.
	rankVirtualPublic
)

// primaryLANPrefixes lists interface name prefixes used by physical LAN
// adapters on macOS, Linux and Windows (matched case-insensitively).
var primaryLANPrefixes = []string{"en", "eth", "wlan", "wi-fi", "wl"}

// primaryLANNames lists interface name fragments used by physical LAN adapters
// whose name does not start with a Latin prefix: a localized Windows adapter is
// named "以太网" (Simplified Chinese) or "イーサネット" (Japanese) rather than
// "Ethernet", so only a containment check recognizes it. Every match is still
// rejected when the same name classifies as virtual, which keeps Hyper-V's
// "vEthernet (...)" switches out of the primary rank.
var primaryLANNames = []string{"ethernet", "以太网", "イーサネット"}

// virtualLANPrefixes lists interface name prefixes used by VPN tunnels,
// VM/container bridges and other adapters whose addresses are typically not
// reachable from other devices on the household LAN.
var virtualLANPrefixes = []string{
	"bridge", "br-", "docker", "vmnet", "vboxnet", "virbr", "veth",
	"utun", "tun", "tap", "wg", "tailscale", "awdl", "llw",
}

// virtualLANNames lists name fragments that mark a virtual adapter even when a
// vendor prefix or suffix precedes them. A Windows Hyper-V / WSL switch is named
// "vEthernet (WSL)" or "vEthernet (Default Switch)", both of which contain a
// primary LAN name and must not be preferred over the physical adapter.
var virtualLANNames = []string{
	"hyper-v", "vethernet", "wsl", "zerotier", "hamachi", "radmin",
	"vmware", "virtualbox", "wireguard", "wintun", "openvpn", "tap-windows", "docker",
}

// IsVirtualLANInterface identifies common host-only switches, tunnels and
// container bridges when choosing interfaces for a LAN service.
func IsVirtualLANInterface(name string) bool {
	return hasAnyPrefix(name, virtualLANPrefixes) || hasAnySubstring(name, virtualLANNames)
}

// selectLocalLANIPv4 picks the best IPv4 address to advertise on the LAN and
// returns "127.0.0.1" when no candidate qualifies.
//
// Candidates on down, loopback or point-to-point interfaces are rejected
// outright, as are addresses that are not unicast IPv4 (IPv6, IPv4 loopback,
// link-local 169.254/16, multicast, unspecified and broadcast). Physical LAN
// adapters — including localized Windows names such as "以太网" — with multicast
// and an RFC 1918 address win, followed by other non-virtual private addresses,
// non-virtual public addresses, then virtual addresses. Virtual switches
// (Hyper-V/WSL "vEthernet (...)", VPN and container bridges) never take the
// physical rank. Equal ranks keep the earliest candidate, i.e. the
// operating system's interface order.
func selectLocalLANIPv4(candidates []lanCandidate) string {
	best := ""
	bestRank := 0
	for _, candidate := range candidates {
		addr, ok := lanCandidateIPv4(candidate)
		if !ok {
			continue
		}
		rank := lanCandidateRank(candidate, addr)
		if best != "" && rank >= bestRank {
			continue
		}
		best = addr.String()
		bestRank = rank
	}
	if best == "" {
		return "127.0.0.1"
	}
	return best
}

// lanCandidateIPv4 validates one candidate and returns its unmapped IPv4 form.
// Unmapping first also rejects IPv4-mapped IPv6 spellings of loopback,
// link-local and multicast addresses, which the netip predicates would
// otherwise classify as ordinary IPv6.
func lanCandidateIPv4(candidate lanCandidate) (netip.Addr, bool) {
	if candidate.Flags&net.FlagUp == 0 ||
		candidate.Flags&net.FlagLoopback != 0 ||
		candidate.Flags&net.FlagPointToPoint != 0 {
		return netip.Addr{}, false
	}
	addr, ok := netip.AddrFromSlice(candidate.Addr)
	if !ok {
		return netip.Addr{}, false
	}
	addr = addr.Unmap()
	if !addr.Is4() || addr.IsLoopback() || addr.IsUnspecified() ||
		addr.IsLinkLocalUnicast() || addr.IsMulticast() {
		return netip.Addr{}, false
	}
	if addr == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return netip.Addr{}, false
	}
	return addr, true
}

// lanCandidateRank maps a valid candidate to its preference rank.
func lanCandidateRank(candidate lanCandidate, addr netip.Addr) int {
	virtual := IsVirtualLANInterface(candidate.Interface)
	// A virtual adapter never ranks as physical: Hyper-V's "vEthernet (WSL)"
	// switch carries a primary LAN name inside it but is not the household NIC.
	primary := !virtual && (hasAnyPrefix(candidate.Interface, primaryLANPrefixes) ||
		hasAnySubstring(candidate.Interface, primaryLANNames))
	multicast := candidate.Flags&net.FlagMulticast != 0
	private := addr.IsPrivate()
	switch {
	case primary && multicast && private:
		return rankPrimaryPrivate
	case !virtual && private:
		return rankNonVirtualPrivate
	case private:
		return rankVirtualPrivate
	case primary && multicast:
		return rankPrimaryPublic
	case !virtual:
		return rankNonVirtualPublic
	default:
		return rankVirtualPublic
	}
}

// hasAnyPrefix reports whether name starts with one of the lowercase prefixes,
// ignoring case so Windows adapter names such as "Ethernet" and "Wi-Fi" match.
func hasAnyPrefix(name string, prefixes []string) bool {
	name = strings.ToLower(name)
	for _, prefix := range prefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// hasAnySubstring reports whether name contains one of the lowercase fragments,
// ignoring case. It recognizes localized Windows adapter names such as "以太网"
// and parenthesized virtual switches such as "vEthernet (WSL)".
func hasAnySubstring(name string, fragments []string) bool {
	name = strings.ToLower(name)
	for _, fragment := range fragments {
		if strings.Contains(name, fragment) {
			return true
		}
	}
	return false
}
