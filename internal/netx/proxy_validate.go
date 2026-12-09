package netx

import (
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// ProxyValidationKind classifies failures from proxy host, port, and URL
// validation so callers can format package-appropriate error messages while
// sharing a single RFC/IDNA/IP/port validator.
type ProxyValidationKind uint8

const (
	ProxyValid ProxyValidationKind = iota
	ProxyErrEmpty
	ProxyErrControlChars
	ProxyErrWhitespace
	ProxyErrBracketMismatch
	ProxyErrIllegalBrackets
	ProxyErrSchemeOrIllegalChars
	ProxyErrInvalidIPv6
	ProxyErrInvalidIPv6Zone
	ProxyErrIllegalChars
	ProxyErrInvalidDNSName
	ProxyErrEmptyDNSLabel
	ProxyErrHyphenDNSLabel
	ProxyErrLongDNSLabel
	ProxyErrInvalidPort
	ProxyErrEmptyPort
	ProxyErrInvalidFormat
	ProxyErrUnsupportedScheme
	ProxyErrTypeConflict
	ProxyErrSOCKS5PortRequired
	ProxyErrAuthorityOnly
	ProxyErrUserInfoForbidden
)

// ValidateProxyDNSName checks whether host is a syntactically valid DNS or
// internationalized hostname label sequence.
func ValidateProxyDNSName(host string) ProxyValidationKind {
	trimmed := strings.TrimSuffix(host, ".")
	if trimmed == "" || len(trimmed) > 253 {
		return ProxyErrInvalidDNSName
	}
	for _, label := range strings.Split(trimmed, ".") {
		if label == "" {
			return ProxyErrEmptyDNSLabel
		}
		if strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return ProxyErrHyphenDNSLabel
		}
		isASCII := true
		for _, r := range label {
			if r <= 0x7f {
				if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
					return ProxyErrIllegalChars
				}
			} else {
				isASCII = false
				if !(unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r)) {
					return ProxyErrIllegalChars
				}
			}
		}
		if isASCII && len(label) > 63 {
			return ProxyErrLongDNSLabel
		}
	}
	return ProxyValid
}

// ValidateProxyHost validates one raw host-only input (IPv4, bracketed or bare
// IPv6 with optional zone, or DNS/IDN name) and returns its normalized spelling.
func ValidateProxyHost(host string) (string, ProxyValidationKind) {
	for _, r := range host {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return "", ProxyErrControlChars
		}
	}
	trimmed := strings.Trim(host, " ")
	if trimmed == "" {
		return "", ProxyErrEmpty
	}
	hasOpen := strings.HasPrefix(trimmed, "[")
	hasClose := strings.HasSuffix(trimmed, "]")
	if hasOpen != hasClose {
		return "", ProxyErrBracketMismatch
	}
	bracketed := hasOpen && hasClose
	unwrapped := trimmed
	if bracketed {
		unwrapped = trimmed[1 : len(trimmed)-1]
		if unwrapped == "" {
			return "", ProxyErrEmpty
		}
	}
	if strings.ContainsAny(unwrapped, "[]") {
		return "", ProxyErrIllegalBrackets
	}
	if strings.Contains(unwrapped, "://") || strings.ContainsAny(unwrapped, "/\\?#@<>\"`{}|^") {
		return "", ProxyErrSchemeOrIllegalChars
	}
	for _, r := range unwrapped {
		if unicode.IsSpace(r) {
			return "", ProxyErrWhitespace
		}
	}
	if bracketed || strings.Contains(unwrapped, ":") {
		addr, err := netip.ParseAddr(unwrapped)
		if err != nil || !addr.Is6() {
			return "", ProxyErrInvalidIPv6
		}
		if z := addr.Zone(); strings.ContainsAny(z, ":%") {
			return "", ProxyErrInvalidIPv6Zone
		}
		if bracketed {
			return "[" + unwrapped + "]", ProxyValid
		}
		return unwrapped, ProxyValid
	}
	if strings.Contains(unwrapped, "%") {
		return "", ProxyErrIllegalChars
	}
	if addr, err := netip.ParseAddr(unwrapped); err == nil && addr.Is4() {
		return unwrapped, ProxyValid
	}
	if kind := ValidateProxyDNSName(unwrapped); kind != ProxyValid {
		return "", kind
	}
	return unwrapped, ProxyValid
}

// ValidateProxyPort validates an optional proxy port string. An empty port is
// legal (protocol default); any non-empty value must be a canonical decimal in
// 1..65535 without leading zeros or signs.
func ValidateProxyPort(port string) (string, ProxyValidationKind) {
	trimmed := strings.TrimSpace(port)
	if trimmed == "" {
		return "", ProxyValid
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			return "", ProxyErrInvalidPort
		}
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil || n <= 0 || n > 65535 || strconv.Itoa(n) != trimmed {
		return "", ProxyErrInvalidPort
	}
	return trimmed, ProxyValid
}

// ProxyURLOptions tunes ParseProxyURL for runtime, share-link, and backup callers.
type ProxyURLOptions struct {
	AllowBareWithoutType bool
	RejectControls       bool
	ValidateHostStrict   bool
	CanonicalPortOnly    bool
	ForbidUserInfo       bool
}

// ParseProxyURL validates and parses a proxy URL or bare host[:port] under the
// given proxyType (HTTP/HTTPS/SOCKS5/SOCKS5H or "") and options.
func ParseProxyURL(proxyType, rawAddr string, opts ProxyURLOptions) (*url.URL, ProxyValidationKind) {
	if opts.RejectControls {
		for _, r := range rawAddr {
			if r < 0x20 || r == 0x7f {
				return nil, ProxyErrControlChars
			}
		}
	}
	addr := strings.TrimSpace(rawAddr)
	if addr == "" {
		return nil, ProxyErrEmpty
	}
	if strings.ContainsAny(addr, " \t\r\n") {
		return nil, ProxyErrWhitespace
	}
	pt := strings.ToUpper(strings.TrimSpace(proxyType))
	full := addr
	if !strings.Contains(full, "://") {
		if pt == "" && !opts.AllowBareWithoutType {
			return nil, ProxyErrInvalidFormat
		}
		defaultScheme := "http"
		switch pt {
		case "HTTPS", "SOCKS5", "SOCKS5H":
			defaultScheme = strings.ToLower(pt)
		}
		full = defaultScheme + "://" + full
	}
	u, err := url.Parse(full)
	if err != nil {
		if strings.Contains(err.Error(), "invalid port") {
			return nil, ProxyErrInvalidPort
		}
		return nil, ProxyErrInvalidFormat
	}
	if strings.HasSuffix(u.Host, ":") {
		return u, ProxyErrEmptyPort
	}
	if u.Host == "" || u.Hostname() == "" ||
		(u.Path != "" && u.Path != "/") || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return nil, ProxyErrInvalidFormat
	}
	schemeLower := strings.ToLower(u.Scheme)
	switch schemeLower {
	case "http", "https", "socks5", "socks5h":
	default:
		return u, ProxyErrUnsupportedScheme
	}
	switch pt {
	case "SOCKS5", "SOCKS5H":
		if schemeLower != "socks5" && schemeLower != "socks5h" {
			return u, ProxyErrTypeConflict
		}
	case "HTTP", "HTTPS":
		if schemeLower != "http" && schemeLower != "https" {
			return u, ProxyErrTypeConflict
		}
	}
	if opts.ForbidUserInfo && u.User != nil {
		return u, ProxyErrUserInfoForbidden
	}
	if opts.ValidateHostStrict {
		if _, kind := ValidateProxyHost(u.Hostname()); kind != ProxyValid {
			return u, kind
		}
	}
	if port := u.Port(); port != "" {
		if opts.CanonicalPortOnly {
			if _, kind := ValidateProxyPort(port); kind != ProxyValid {
				return u, ProxyErrInvalidPort
			}
		} else {
			n, err := strconv.Atoi(port)
			if err != nil || n <= 0 || n > 65535 {
				return u, ProxyErrInvalidPort
			}
		}
	} else if pt != "" && strings.HasPrefix(schemeLower, "socks5") {
		return u, ProxyErrSOCKS5PortRequired
	}
	return u, ProxyValid
}
