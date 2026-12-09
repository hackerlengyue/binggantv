package netx

import (
	"net/netip"
	"strconv"
	"strings"
)

// ParseLegacyIPv4 parses short, decimal-integer, octal, and hexadecimal IPv4
// spellings recognized by native resolvers and browser URL parsers (e.g.
// "127.1", "2130706433", "0x7f000001", "0177.0.0.1").
// When allowBareHexZero is true, WHATWG-style bare "0x" / "0X" components are
// interpreted as 0; otherwise they are rejected as invalid.
func ParseLegacyIPv4(host string, allowBareHexZero bool) netip.Addr {
	if host == "" || host[0] < '0' || host[0] > '9' {
		return netip.Addr{}
	}
	var parts [4]string
	nParts := 0
	rest := host
	for {
		if nParts >= len(parts) {
			return netip.Addr{}
		}
		part, after, more := strings.Cut(rest, ".")
		if part == "" || part[0] < '0' || part[0] > '9' {
			return netip.Addr{}
		}
		parts[nParts] = part
		nParts++
		if !more {
			break
		}
		rest = after
	}
	var addr [4]byte
	for i := 0; i < nParts; i++ {
		part := parts[i]
		base := 10
		if strings.HasPrefix(part, "0x") || strings.HasPrefix(part, "0X") {
			part, base = part[2:], 16
			if part == "" {
				if !allowBareHexZero {
					return netip.Addr{}
				}
				part = "0"
			}
		} else if len(part) > 1 && part[0] == '0' {
			part, base = part[1:], 8
			if part == "" {
				part = "0"
			}
		}
		last := i == nParts-1
		bits := 8
		if last {
			bits = 8 * (len(addr) - i)
		}
		value, err := strconv.ParseUint(part, base, bits)
		if err != nil {
			return netip.Addr{}
		}
		if last {
			for j := len(addr) - 1; j >= i; j-- {
				addr[j] = byte(value)
				value >>= 8
			}
		} else {
			addr[i] = byte(value)
		}
	}
	return netip.AddrFrom4(addr)
}

// ParseHostIPRaw parses host as an IP literal (IPv4, IPv6, or legacy IPv4
// spelling) without unmapping IPv4-mapped IPv6 addresses.
func ParseHostIPRaw(host string) netip.Addr {
	if host == "" {
		return netip.Addr{}
	}
	// Quick reject for DNS hostnames: IPv4/legacy numeric IPs start with an ASCII
	// digit and IPv6 literals always contain ':'.
	if (host[0] < '0' || host[0] > '9') && strings.IndexByte(host, ':') < 0 {
		return netip.Addr{}
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr
	}
	return ParseLegacyIPv4(host, false)
}

// ParseHostIP parses host as an IP literal (IPv4, IPv6, or legacy IPv4
// spelling) and unmaps IPv4-mapped IPv6 addresses to their IPv4 form.
func ParseHostIP(host string) netip.Addr {
	addr := ParseHostIPRaw(host)
	if addr.IsValid() {
		return addr.Unmap()
	}
	return addr
}

// EmbeddedIPv4Mode controls how local-use NAT64 (RFC 8215 64:ff9b:1::/48)
// transition addresses are unwrapped alongside the fixed-layout prefixes.
type EmbeddedIPv4Mode uint8

const (
	// EmbeddedIPv4Standard unwraps fixed-layout transition prefixes (well-known
	// NAT64, IPv4-compatible, SIIT, 6to4, Teredo, and ISATAP) without local-use NAT64.
	EmbeddedIPv4Standard EmbeddedIPv4Mode = iota
	// EmbeddedIPv4NAT64LocalCanonical96 additionally unwraps canonical /96
	// local-use NAT64 (bytes 6..11 all zero) and skips ISATAP under 64:ff9b:1::/48.
	EmbeddedIPv4NAT64LocalCanonical96
	// EmbeddedIPv4NAT64LocalAmbiguous unwraps all RFC 6052 layouts under
	// 64:ff9b:1::/48 (requiring the mandatory zero u-octet b[8]==0 for /48,/56,/64)
	// plus ISATAP.
	EmbeddedIPv4NAT64LocalAmbiguous
	// EmbeddedIPv4NAT64LocalAll unwraps /96, unconstrained /48, u-octet-checked
	// /56 and /64 under 64:ff9b:1::/48, plus ISATAP.
	EmbeddedIPv4NAT64LocalAll
)

var (
	// Well-known NAT64 prefix (RFC 6052): embedded IPv4 in low 32 bits.
	nat64WellKnownPrefix = netip.MustParsePrefix("64:ff9b::/96")
	// Local-use NAT64 prefix (RFC 8215): operator-defined prefix length.
	nat64LocalPrefix = netip.MustParsePrefix("64:ff9b:1::/48")
	// Deprecated IPv4-compatible prefix (RFC 4291): embedded IPv4 in low 32 bits.
	ipv4CompatiblePrefix = netip.MustParsePrefix("::/96")
	// SIIT IPv4-translated prefix (RFC 2765): embedded IPv4 in low 32 bits.
	ipv4TranslatedPrefix = netip.MustParsePrefix("::ffff:0:0:0/96")
	// 6to4 prefix (RFC 3056): embedded IPv4 in bits 16-47.
	sixToFourPrefix = netip.MustParsePrefix("2002::/16")
	// Teredo prefix (RFC 4380): server IPv4 in bits 32-63 and inverted client IPv4 in low 32 bits.
	teredoPrefix = netip.MustParsePrefix("2001::/32")
)

// UnwrapEmbeddedIPv4s extracts any IPv4 addresses carried inside an IPv6
// transition address (well-known/local-use NAT64, IPv4-compatible, SIIT, 6to4,
// Teredo, and ISATAP). Invalid entries in the returned array are zero-valued.
func UnwrapEmbeddedIPv4s(addr netip.Addr, mode EmbeddedIPv4Mode) [6]netip.Addr {
	var embedded [6]netip.Addr
	if !addr.Is6() || addr.Is4In6() {
		return embedded
	}
	b := addr.As16()
	inNAT64Local := nat64LocalPrefix.Contains(addr)
	switch {
	case inNAT64Local && mode != EmbeddedIPv4Standard:
		canonical96 := b[6]|b[7]|b[8]|b[9]|b[10]|b[11] == 0
		if mode != EmbeddedIPv4NAT64LocalCanonical96 || canonical96 {
			embedded[0] = netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
		}
		if mode == EmbeddedIPv4NAT64LocalAll {
			embedded[1] = netip.AddrFrom4([4]byte{b[6], b[7], b[9], b[10]})
			if b[8] == 0 {
				embedded[2] = netip.AddrFrom4([4]byte{b[7], b[9], b[10], b[11]})
				embedded[3] = netip.AddrFrom4([4]byte{b[9], b[10], b[11], b[12]})
			}
		} else if mode == EmbeddedIPv4NAT64LocalAmbiguous && !canonical96 && b[8] == 0 {
			embedded[1] = netip.AddrFrom4([4]byte{b[6], b[7], b[9], b[10]})
			embedded[2] = netip.AddrFrom4([4]byte{b[7], b[9], b[10], b[11]})
			embedded[3] = netip.AddrFrom4([4]byte{b[9], b[10], b[11], b[12]})
		}
	case nat64WellKnownPrefix.Contains(addr), ipv4TranslatedPrefix.Contains(addr),
		ipv4CompatiblePrefix.Contains(addr) && !addr.IsLoopback() && !addr.IsUnspecified():
		embedded[0] = netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	case sixToFourPrefix.Contains(addr):
		embedded[0] = netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]})
	case teredoPrefix.Contains(addr):
		embedded[0] = netip.AddrFrom4([4]byte{b[4], b[5], b[6], b[7]})
		embedded[1] = netip.AddrFrom4([4]byte{^b[12], ^b[13], ^b[14], ^b[15]})
	}
	// ISATAP's interface ID is independent of the routing prefix (RFC 5214).
	if (mode != EmbeddedIPv4NAT64LocalCanonical96 || !inNAT64Local) &&
		(b[8] == 0 || b[8] == 2) && b[9] == 0 && b[10] == 0x5e && b[11] == 0xfe {
		embedded[5] = netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	}
	return embedded
}

// IsCloudMetadataHost reports whether a normalized, lowercased, trailing-dot-stripped
// hostname matches a well-known cloud instance-metadata DNS name.
func IsCloudMetadataHost(host string) bool {
	switch host {
	case "metadata",
		"metadata.google.internal",
		"metadata.goog",
		"metadata.azure.internal",
		"instance-data",
		"instance-data.ec2.internal":
		return true
	default:
		return false
	}
}
