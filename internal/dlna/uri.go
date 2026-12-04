package dlna

import (
	"net"
	"net/url"
	"strings"
)

// NormalizeMediaURI returns a canonical spelling for an HTTP(S) media URI so
// equivalent forms reported by DLNA renderers compare equal and share map keys.
//
// For HTTP(S) URIs it:
//   - lowercases scheme and host,
//   - strips default ports (:80 for http, :443 for https) and empty ports,
//   - normalizes an empty path to "/",
//   - decodes RFC 3986 unreserved percent-escapes ([A-Za-z0-9._~-]) and
//     uppercases the hex digits of remaining reserved percent-escapes in path
//     and query while preserving reserved escapes (%2F, %3F, %23, %26, %3D,
//     %2B, etc.) and preserving path/query distinctions that can name different
//     resources.
//
// Non-HTTP(S) and unparseable inputs are returned trimmed.
func NormalizeMediaURI(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return trimmed
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return trimmed
	}
	hostname := strings.ToLower(parsed.Hostname())
	if hostname == "" {
		return trimmed
	}
	port := parsed.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	host := hostname
	if port != "" {
		host = net.JoinHostPort(hostname, port)
	} else if strings.Contains(hostname, ":") {
		host = "[" + hostname + "]"
	}

	rawPath := parsed.RawPath
	if rawPath == "" {
		rawPath = parsed.EscapedPath()
	}
	if rawPath == "" {
		rawPath = "/"
	} else {
		rawPath = normalizePercentEncoding(rawPath)
	}

	var b strings.Builder
	b.Grow(len(trimmed) + 4)
	b.WriteString(scheme)
	b.WriteString("://")
	if parsed.User != nil {
		b.WriteString(parsed.User.String())
		b.WriteByte('@')
	}
	b.WriteString(host)
	b.WriteString(rawPath)
	if parsed.ForceQuery || parsed.RawQuery != "" {
		b.WriteByte('?')
		b.WriteString(normalizePercentEncoding(parsed.RawQuery))
	}
	if frag := parsed.EscapedFragment(); frag != "" {
		b.WriteByte('#')
		b.WriteString(normalizePercentEncoding(frag))
	}
	return b.String()
}

// SameMediaURI reports whether a and b refer to the same non-empty media URI
// after normalizing equivalent HTTP(S) URI spellings.
func SameMediaURI(a, b string) bool {
	na := NormalizeMediaURI(a)
	if na == "" {
		return false
	}
	return na == NormalizeMediaURI(b)
}

func normalizePercentEncoding(s string) string {
	if !strings.ContainsRune(s, '%') {
		return s
	}
	const upperHex = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := hexNibble(s[i+1])
			lo, ok2 := hexNibble(s[i+2])
			if ok1 && ok2 {
				val := (hi << 4) | lo
				if isRFC3986Unreserved(val) {
					b.WriteByte(val)
				} else {
					b.WriteByte('%')
					b.WriteByte(upperHex[hi])
					b.WriteByte(upperHex[lo])
				}
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func hexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

func isRFC3986Unreserved(c byte) bool {
	return (c >= 'A' && c <= 'Z') ||
		(c >= 'a' && c <= 'z') ||
		(c >= '0' && c <= '9') ||
		c == '-' || c == '.' || c == '_' || c == '~'
}
