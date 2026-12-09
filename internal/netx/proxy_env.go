package netx

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// RedactProxyURL masks credentials in a proxy URL so logs and validation errors never
// leak plaintext passwords, even when the URL is malformed or contains unescaped '/',
// '?', '#', or '@' characters inside userinfo.
func RedactProxyURL(raw string) string {
	rest := raw
	lead := 0
	// Only a real RFC 3986 scheme may be skipped over. A schemeless address such as
	// "alice:sec://ret@proxy.example:8080" carries the ':' of "alice:sec" before the
	// "://", and treating that as a scheme delimiter would leave "sec://" outside the
	// redacted userinfo and leak it.
	if i := strings.Index(rest, "://"); i >= 0 && isURIScheme(rest[:i]) {
		lead = i + 3
		rest = rest[lead:]
	}
	at := strings.LastIndexByte(rest, '@')
	if at < 0 {
		return raw
	}
	colon := strings.IndexByte(rest[:at], ':')
	if colon < 0 {
		return raw[:lead] + "***" + raw[lead+at:]
	}
	return raw[:lead+colon] + ":***" + raw[lead+at:]
}

// isURIScheme reports whether s is an RFC 3986 scheme: an ASCII letter followed by ASCII
// letters, digits, '+', '-' or '.'.
func isURIScheme(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return false
		}
	}
	return true
}

// proxyPort returns the port section of a proxy URL host. present reports whether a port was
// written at all and valid whether it is a usable port number. url.URL.Port reports "" both
// for an omitted port and for a malformed one, which would let a malformed port pass as the
// scheme's default.
func proxyPort(host string) (port string, present, valid bool) {
	colon := strings.LastIndexByte(host, ':')
	if strings.HasPrefix(host, "[") {
		end := strings.IndexByte(host, ']')
		if end < 0 {
			return "", true, false
		}
		if end+1 == len(host) {
			return "", false, false
		}
		if host[end+1] != ':' {
			return host[end+1:], true, false
		}
		colon = end + 1
	}
	if colon < 0 {
		return "", false, false
	}
	port = host[colon+1:]
	if port == "" {
		return "", true, false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return port, true, false
		}
	}
	n, err := strconv.Atoi(port)
	return port, true, err == nil && n > 0 && n <= 65535
}

// proxyHostWithDefaultPort returns the authority with the scheme's default port
// appended when no port was written. FFmpeg's HTTP proxy parser rejects
// "http://proxy.example" with "Port missing in uri", while credentials and IPv6
// brackets live outside the authority so appending ":80" changes nothing else.
func proxyHostWithDefaultPort(host, port string) string {
	if _, present, _ := proxyPort(host); present {
		return host
	}
	return host + ":" + port
}

func stripProxyEnvVars(baseEnv []string) []string {
	out := make([]string, 0, len(baseEnv)+6)
	for _, kv := range baseEnv {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			out = append(out, kv)
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "http_proxy", "https_proxy", "all_proxy", "no_proxy":
			continue
		default:
			out = append(out, kv)
		}
	}
	return out
}

// LocalLoopbackDirectEnv strips inherited proxy environment variables so a subprocess talking
// strictly to an internal 127.0.0.1 loopback proxy connects directly without parent proxy hijacking.
func LocalLoopbackDirectEnv(baseEnv []string) []string {
	return append(stripProxyEnvVars(baseEnv), "NO_PROXY=127.0.0.1,localhost,::1", "no_proxy=127.0.0.1,localhost,::1")
}

// NoProxyEnv strips inherited proxy environment variables so a subprocess connects directly
// when the user explicitly disabled the system HTTP proxy and configured no custom proxy.
func NoProxyEnv(baseEnv []string) []string {
	return stripProxyEnvVars(baseEnv)
}

// SubprocessProxyEnv validates rawProxyURL (failing closed on any malformed or unsupported value)
// and returns an updated process environment with http_proxy/https_proxy explicitly enforced and
// inherited no_proxy cleared (so explicit proxies cannot be bypassed by ambient no_proxy rules).
// For HTTPS and SOCKS5 proxies it starts a local loopback HTTP bridge and returns a cleanup function.
func SubprocessProxyEnv(baseEnv []string, rawProxyURL string) (env []string, cleanup func(), err error) {
	return SubprocessProxyEnvWithNoProxy(baseEnv, rawProxyURL, "")
}

// SubprocessProxyEnvWithNoProxy sets the proxy and its bypass list for a subprocess.
func SubprocessProxyEnvWithNoProxy(baseEnv []string, rawProxyURL, noProxy string) (env []string, cleanup func(), err error) {
	noop := func() {}
	p := strings.TrimSpace(rawProxyURL)
	if p == "" {
		return baseEnv, noop, nil
	}
	// A bypass list is handed to the subprocess verbatim, so it must be a value an
	// environment entry can carry: a NUL would end the entry early and split the rest of
	// the environment.
	if strings.IndexFunc(noProxy, unicode.IsControl) >= 0 {
		return nil, noop, fmt.Errorf("invalid no_proxy list %q", noProxy)
	}
	if strings.IndexFunc(p, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) >= 0 {
		return nil, noop, fmt.Errorf("invalid proxy URL %q", RedactProxyURL(p))
	}
	pu, err := url.Parse(p)
	// Reject URLs where an unescaped '/', '?', or '#' inside userinfo caused url.Parse to
	// split the password into Path/RawQuery/Fragment (leaving '@' after the split).
	if err != nil || pu.Host == "" || pu.Hostname() == "" || strings.HasSuffix(pu.Host, ":") ||
		strings.Contains(pu.Path, "@") || strings.Contains(pu.RawQuery, "@") || strings.Contains(pu.Fragment, "@") {
		return nil, noop, fmt.Errorf("invalid proxy URL %q", RedactProxyURL(p))
	}
	scheme := strings.ToLower(strings.TrimSpace(pu.Scheme))
	switch scheme {
	case "http":
		if port, present, valid := proxyPort(pu.Host); present && !valid {
			return nil, noop, fmt.Errorf("invalid proxy port %q", port)
		}
		target := *pu
		target.Host = proxyHostWithDefaultPort(target.Host, "80")
		out := mediaProxyEnv(baseEnv, target.String(), noProxy)
		return out, noop, nil
	case "https":
		if port, present, valid := proxyPort(pu.Host); present && !valid {
			return nil, noop, fmt.Errorf("invalid proxy port %q", port)
		}
		// FFmpeg/FFprobe (libavformat/http.c) only honor http:// in http_proxy and
		// silently fall back to direct connections for https:// proxies. Bridge HTTPS
		// proxies through a local loopback HTTP proxy that speaks TLS upstream.
		upstream := *pu
		upstream.Host = proxyHostWithDefaultPort(upstream.Host, "443")
		return StartLocalProxyBridgeEnv(baseEnv, func(*http.Request) (*url.URL, error) {
			u := upstream
			return &u, nil
		}, noProxy, "local HTTPS proxy bridge")
	case "socks5", "socks5h":
		port, present, valid := proxyPort(pu.Host)
		if present && !valid {
			return nil, noop, fmt.Errorf("invalid SOCKS5 proxy port %q", port)
		}
		portInt := 1080 // proxyTCPAddr's default for a portless socks5 URL
		if present {
			portInt, _ = strconv.Atoi(port)
		}
		user, pass := "", ""
		if pu.User != nil {
			user = pu.User.Username()
			pass, _ = pu.User.Password()
		}
		bridge := NewSocksBridge(pu.Hostname(), uint16(portInt), user, pass)
		// Same reasoning as the HTTPS bridge above: a loopback SOCKS5 bridge
		// without credentials is a machine-wide open relay.
		bridge.EnableLocalAuth()
		localProxy, bErr := bridge.Start()
		if bErr != nil {
			return nil, noop, fmt.Errorf("start local SOCKS5 proxy bridge: %w", bErr)
		}
		out := mediaProxyEnv(baseEnv, localProxy, noProxy)
		return out, func() { _ = bridge.Close() }, nil
	default:
		return nil, noop, fmt.Errorf("unsupported proxy scheme %q", pu.Scheme)
	}
}

// StartLocalProxyBridgeEnv starts an authenticated local loopback dynamic HTTP
// proxy bridge for media subprocesses (suppressing interim responses that confuse
// FFmpeg/FFprobe) and returns the updated proxy environment and cleanup closure.
func StartLocalProxyBridgeEnv(baseEnv []string, resolver func(*http.Request) (*url.URL, error), noProxy, errLabel string) ([]string, func(), error) {
	noop := func() {}
	if strings.IndexFunc(noProxy, unicode.IsControl) >= 0 {
		return nil, noop, fmt.Errorf("invalid no_proxy list %q", noProxy)
	}
	bridge := NewDynamicProxyBridge(resolver)
	bridge.SuppressInterimResponses = true
	bridge.EnableLocalAuth()
	localProxy, err := bridge.Start()
	if err != nil {
		return nil, noop, fmt.Errorf("start %s: %w", errLabel, err)
	}
	cleanup := func() { _ = bridge.Close() }
	out := mediaProxyEnv(baseEnv, localProxy, noProxy)
	return out, cleanup, nil
}

// Windows os/exec keeps only the last case-insensitive occurrence. Keep the
// lowercase spelling consumed by POSIX-style media helpers in that position.
func mediaProxyEnv(baseEnv []string, target, noProxy string) []string {
	return append(stripProxyEnvVars(baseEnv),
		"HTTP_PROXY="+target, "http_proxy="+target,
		"HTTPS_PROXY="+target, "https_proxy="+target,
		"NO_PROXY="+noProxy, "no_proxy="+noProxy,
	)
}
