package dlna

import "strings"

// ipv6SocketNetwork reports whether the network string a dialer's Control
// callback receives names an IPv6 socket. net resolves "tcp"/"udp" to the
// address family it actually opened and reports it here as "tcp6" or "udp6",
// so interface-binding socket options must be chosen from this value rather
// than from the caller's original network string.
func ipv6SocketNetwork(network string) bool {
	return strings.HasSuffix(network, "6")
}
