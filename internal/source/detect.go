package source

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/regexp"
	"github.com/egoist/mygo/netproxy"

	"kankan/internal/model"
)

// ProxyConfig configures proxy behavior for live-TV source HTTP requests.
type ProxyConfig struct {
	UseSystemProxy  bool
	UseCustomProxy  bool
	CustomProxyType string // "HTTP" or "SOCKS5"
	CustomProxyAddr string // "host:port" or full URL
}

// ParseProxyURL validates and builds a proxy URL for HTTP or SOCKS5 custom proxy settings.
// When proxyType is explicitly "HTTP" or "SOCKS5", conflicting URL schemes are rejected.
// When proxyType is empty (e.g. environment proxy variables), any supported scheme is accepted.
func ParseProxyURL(proxyType, rawAddr string) (*url.URL, error) {
	addr := strings.TrimSpace(rawAddr)
	if addr == "" {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: "已启用自定义代理，但代理地址为空（请填写 host:port）"}
	}
	if strings.ContainsAny(addr, " \t\r\n") {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: "自定义代理地址格式无效，不能包含空白字符"}
	}
	pt := strings.ToUpper(strings.TrimSpace(proxyType))
	defaultScheme := "http"
	if pt == "SOCKS5" {
		defaultScheme = "socks5"
	}
	full := addr
	if !strings.Contains(full, "://") {
		full = defaultScheme + "://" + full
	}
	u, err := url.Parse(full)
	if err != nil || u.Host == "" || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") ||
		(u.Path != "" && u.Path != "/") || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: fmt.Sprintf("自定义代理地址格式无效：%s", redactProxyAddr(addr))}
	}
	schemeLower := strings.ToLower(u.Scheme)
	switch schemeLower {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: fmt.Sprintf("不支持的代理协议：%s", u.Scheme)}
	}
	switch pt {
	case "SOCKS5":
		if schemeLower != "socks5" && schemeLower != "socks5h" {
			return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: fmt.Sprintf("当前已选择 SOCKS5 代理，地址协议与所选类型冲突：%s", u.Scheme)}
		}
	case "HTTP":
		if schemeLower != "http" && schemeLower != "https" {
			return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: fmt.Sprintf("当前已选择 HTTP 代理，地址协议与所选类型冲突：%s", u.Scheme)}
		}
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n <= 0 || n > 65535 {
			return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: fmt.Sprintf("自定义代理端口无效：%s", port)}
		}
	} else if pt != "" && strings.HasPrefix(schemeLower, "socks5") {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: "SOCKS5 代理地址必须包含端口号（格式 host:port）"}
	}
	return withDefaultSOCKSPort(u), nil
}

func isValidURLScheme(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isAlpha {
				return false
			}
		} else if !isAlpha && !isDigit && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

// redactProxyAddr masks proxy credentials in raw address strings before reporting validation errors,
// including malformed URLs where unescaped '/', '?', '#', '@', or '://' appear inside the password.
func redactProxyAddr(raw string) string {
	lead := 0
	if i := strings.Index(raw, "://"); i > 0 && isValidURLScheme(raw[:i]) {
		lead = i + 3
	}
	rest := raw[lead:]
	at := strings.LastIndexByte(rest, '@')
	if at < 0 {
		return raw
	}
	userinfo := rest[:at]
	if colon := strings.IndexByte(userinfo, ':'); colon >= 0 {
		return raw[:lead+colon] + ":***" + rest[at:]
	}
	return raw[:lead] + "***" + rest[at:]
}

func withDefaultSOCKSPort(u *url.URL) *url.URL {
	if u == nil || u.Hostname() == "" || u.Port() != "" || (u.Scheme != "socks5" && u.Scheme != "socks5h") {
		return u
	}
	normalized := *u
	normalized.Host = net.JoinHostPort(u.Hostname(), "1080")
	return &normalized
}

// NewHTTPClient returns an HTTP client configured with timeout and proxy preferences.
func NewHTTPClient(timeout time.Duration, proxy ProxyConfig) (*http.Client, error) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	baseTr, ok := http.DefaultTransport.(*http.Transport)
	var tr *http.Transport
	if ok && baseTr != nil {
		tr = baseTr.Clone()
	} else {
		tr = &http.Transport{}
	}
	switch {
	case proxy.UseCustomProxy:
		u, err := ParseProxyURL(proxy.CustomProxyType, proxy.CustomProxyAddr)
		if err != nil {
			return nil, err
		}
		tr.Proxy = http.ProxyURL(u)
	case proxy.UseSystemProxy:
		tr.Proxy = systemProxyDynamic
	default:
		tr.Proxy = nil
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}, nil
}

var proxyEnvNames = [...]string{
	"HTTP_PROXY", "http_proxy",
	"HTTPS_PROXY", "https_proxy",
	"ALL_PROXY", "all_proxy",
	"NO_PROXY", "no_proxy",
}

const httpProxyProbe = "http://proxy-probe.invalid/"
const httpsProxyProbe = "https://proxy-probe.invalid/"

// nativeSystemProxy resolves OS-level proxy settings via MyGo's native desktop proxy resolver
// (macOS CFNetwork, Windows WinHTTP, Linux GIO/libproxy). Overridden only in unit tests.
var nativeSystemProxy = netproxy.Proxy

func hasAnyProxyEnv() bool {
	if hasStandardProxyEnv() {
		return true
	}
	_, found := systemNoProxyEnv(os.Environ())
	return found
}

func hasStandardProxyEnv() bool {
	for _, k := range proxyEnvNames {
		if os.Getenv(k) != "" {
			return true
		}
	}
	return false
}

// systemNoProxyEnv merges the canonical spellings followed by any other casing.
func systemNoProxyEnv(env []string) (rules string, found bool) {
	values := []string{"", ""}
	for _, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || value == "" || !strings.EqualFold(name, "no_proxy") {
			continue
		}
		found = true
		switch name {
		case "NO_PROXY":
			values[0] = value
		case "no_proxy":
			values[1] = value
		default:
			values = append(values, value)
		}
	}
	var bypass []string
	for _, value := range values {
		for rule := range strings.SplitSeq(value, ",") {
			if rule = strings.TrimSpace(rule); rule != "" && !slices.Contains(bypass, rule) {
				bypass = append(bypass, rule)
			}
		}
	}
	return strings.Join(bypass, ","), found
}

func isLoopbackHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.IsLoopback()
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// systemProxyDynamic resolves the proxy for req when "系统 HTTP 代理" is enabled:
//  1. Loopback hosts always connect directly.
//  2. When any proxy environment variable (HTTP_PROXY/HTTPS_PROXY/ALL_PROXY/NO_PROXY) is set,
//     evaluate it dynamically (without net/http's process-wide sync.Once cache) so explicit
//     environment settings win and reflect runtime changes immediately.
//  3. Otherwise delegate to MyGo's native OS proxy resolver (CFNetwork / WinHTTP / GIO).
func systemProxyDynamic(req *http.Request) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	if isLoopbackHost(req.URL.Hostname()) {
		return nil, nil
	}
	if noProxy, found := systemNoProxyEnv(os.Environ()); found || hasStandardProxyEnv() {
		return proxyFromEnvironment(req, os.Getenv, noProxy)
	}
	proxy, err := nativeSystemProxy(req)
	return withDefaultSOCKSPort(proxy), err
}

// SystemProxyDynamic resolves the proxy for req using dynamic environment evaluation
// (HTTP_PROXY/HTTPS_PROXY/ALL_PROXY in upper or lower case, NO_PROXY in any case, plus native OS proxy).
func SystemProxyDynamic(req *http.Request) (*url.URL, error) {
	return systemProxyDynamic(req)
}

// EffectiveSystemProxyForURL resolves the effective system proxy URL string for rawURL
// using the exact same dynamic resolver (including NO_PROXY / lowercase env vars / native OS proxy)
// used by managed HTTP clients, or "" when rawURL connects directly or resolution fails.
func EffectiveSystemProxyForURL(rawURL string) string {
	p, err := EffectiveSystemProxyForURLWithError(rawURL)
	if err != nil {
		return ""
	}
	return p
}

// EffectiveSystemProxyForURLWithError resolves the effective system proxy URL string for rawURL,
// distinguishing a valid direct route ("", nil) from a proxy configuration or resolver error.
func EffectiveSystemProxyForURLWithError(rawURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil || u.Scheme == "" || u.Host == "" {
		return "", nil
	}
	req := &http.Request{URL: u}
	p, pErr := systemProxyDynamic(req)
	if pErr != nil {
		return "", pErr
	}
	if p != nil {
		return p.String(), nil
	}
	return "", nil
}

// SystemProxyTransportKey identifies the system proxy policy for a cached request.
// A redirect can use a proxy even when the first hop bypasses it.
func SystemProxyTransportKey(rawURL string) string {
	return CaptureSystemProxySnapshot().TransportKey(rawURL)
}

func getEnvAny(keys ...string) string {
	return firstProxyEnv(os.Getenv, keys...)
}

func firstProxyEnv(getenv func(string) string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func proxyFromEnvironment(req *http.Request, getenv func(string) string, noProxy string) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	host := strings.ToLower(req.URL.Hostname())
	if isLoopbackHost(host) {
		return nil, nil
	}
	if matchesNoProxy(req.URL.Scheme, req.URL.Host, host, noProxy) {
		return nil, nil
	}
	return proxyForScheme(req.URL.Scheme, getenv)
}

func proxyForSchemeFromEnv(scheme string) (*url.URL, error) {
	return proxyForScheme(scheme, os.Getenv)
}

func proxyForScheme(scheme string, getenv func(string) string) (*url.URL, error) {
	var raw string
	switch strings.ToLower(scheme) {
	case "https":
		raw = firstProxyEnv(getenv, "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy")
	case "http":
		raw = firstProxyEnv(getenv, "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy")
	default:
		raw = firstProxyEnv(getenv, "ALL_PROXY", "all_proxy")
	}
	if raw == "" {
		return nil, nil
	}
	return ParseProxyURL("", raw)
}

func matchesNoProxy(scheme, hostPort, hostname, noProxy string) bool {
	if strings.TrimSpace(noProxy) == "" {
		return false
	}
	reqIP := net.ParseIP(hostname)
	reqPort := ""
	if _, p, err := net.SplitHostPort(hostPort); err == nil {
		reqPort = p
	} else {
		switch strings.ToLower(scheme) {
		case "http":
			reqPort = "80"
		case "https":
			reqPort = "443"
		}
	}
	for _, entry := range strings.Split(noProxy, ",") {
		p := strings.ToLower(strings.TrimSpace(entry))
		if p == "" {
			continue
		}
		if p == "*" {
			return true
		}
		if reqIP != nil && strings.Contains(p, "/") {
			if _, cidr, err := net.ParseCIDR(p); err == nil && cidr.Contains(reqIP) {
				return true
			}
			continue
		}
		pHost, pPort := p, ""
		if h, pt, err := net.SplitHostPort(p); err == nil {
			pHost, pPort = h, pt
		}
		pHost = strings.Trim(pHost, "[]")
		if pPort != "" && pPort != reqPort {
			continue
		}
		if strings.HasPrefix(pHost, "*.") && len(pHost) > 2 {
			pHost = pHost[1:]
		}
		if strings.HasPrefix(pHost, ".") {
			// Leading-dot NO_PROXY entries match subdomains only, never the parent host itself.
			if strings.HasSuffix(hostname, pHost) && len(hostname) > len(pHost) {
				return true
			}
		} else if hostname == pHost || strings.HasSuffix(hostname, "."+pHost) {
			return true
		}
	}
	return false
}

// DefaultUserAgent returns a platform-derived default User-Agent matching the host OS.
func DefaultUserAgent() string {
	switch runtime.GOOS {
	case "darwin":
		return "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Safari/605.1.15"
	case "windows":
		return "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	default:
		return "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	}
}

// DefaultHTTPClient returns a configured HTTP client for live-TV source fetching.
func DefaultHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	c, _ := NewHTTPClient(timeout, ProxyConfig{UseSystemProxy: true})
	return c
}

// splitHeaderKV splits a single header assignment at the earliest valid '=' or ':' delimiter.
// Returns key, value, delimiter ('=' or ':'), ok.
func splitHeaderKV(seg string) (string, string, byte, bool) {
	eqIdx := strings.IndexByte(seg, '=')
	colIdx := strings.IndexByte(seg, ':')
	var delim byte
	idx := -1
	switch {
	case eqIdx >= 0 && (colIdx < 0 || eqIdx < colIdx):
		idx = eqIdx
		delim = '='
	case colIdx >= 0:
		idx = colIdx
		delim = ':'
	default:
		return "", "", 0, false
	}
	k := strings.TrimSpace(seg[:idx])
	v := strings.TrimSpace(seg[idx+1:])
	if k == "" || strings.ContainsAny(k, " \t") {
		return "", "", 0, false
	}
	return k, v, delim, true
}

// semicolonValueHeaders are HTTP headers whose standard syntax natively uses ';' inside a single
// header value (cookie pairs, media-type parameters, link params, etc.).
var semicolonValueHeaders = map[string]struct{}{
	"cookie":                    {},
	"content-type":              {},
	"content-disposition":       {},
	"accept":                    {},
	"accept-language":           {},
	"accept-encoding":           {},
	"cache-control":             {},
	"link":                      {},
	"forwarded":                 {},
	"prefer":                    {},
	"strict-transport-security": {},
}

// ParseCustomHeaders parses APTV-style custom headers ("Name=Value" or "Name: Value" separated
// by newline, or ';' on single-line '=' notation).
//   - Standard "Name: Value" lines always treat the entire remainder of the line as the header value,
//     preserving any semicolon parameters (e.g. Content-Type: application/ld+json; profile="...").
//   - Semicolon-parameterized headers (Cookie, Content-Type, Accept*, etc.) also consume the entire
//     remainder of their line when written with '='.
func ParseCustomHeaders(raw string) map[string]string {
	out := make(map[string]string)
	if strings.TrimSpace(raw) == "" {
		return out
	}
	normalized := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(raw)
	keyByLower := make(map[string]string)
	setHeader := func(k, v string) {
		lk := strings.ToLower(k)
		if prev, ok := keyByLower[lk]; ok && prev != k {
			delete(out, prev)
		}
		keyByLower[lk] = k
		out[k] = v
	}

	for _, line := range strings.Split(normalized, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Standard RFC 9110 "Name: Value" syntax is always one header per line; never split on ';'.
		if firstK, firstV, delim, ok := splitHeaderKV(line); ok && delim == ':' {
			setHeader(firstK, firstV)
			continue
		}
		var curKey string
		rest := line
		for rest != "" {
			var seg string
			if idx := strings.IndexByte(rest, ';'); idx >= 0 {
				seg = strings.TrimSpace(rest[:idx])
				rest = strings.TrimSpace(rest[idx+1:])
			} else {
				seg = strings.TrimSpace(rest)
				rest = ""
			}
			if seg == "" {
				continue
			}
			k, v, _, ok := splitHeaderKV(seg)
			if !ok {
				if curKey != "" {
					out[curKey] = out[curKey] + "; " + seg
				}
				continue
			}
			if _, wholeLine := semicolonValueHeaders[strings.ToLower(k)]; wholeLine {
				// Semicolon-delimited header value: consume the rest of this line verbatim.
				val := v
				if rest != "" {
					if val != "" {
						val = val + "; " + rest
					} else {
						val = rest
					}
				}
				setHeader(k, val)
				break
			}
			setHeader(k, v)
			curKey = k
		}
	}
	return out
}

// ApplyHeaders merges defaults and config-level headers onto an HTTP request.
// Host overrides are applied via req.Host because net/http ignores req.Header["Host"].
func ApplyHeaders(req *http.Request, headers map[string]string, fallbackUA string) {
	if strings.TrimSpace(fallbackUA) == "" {
		fallbackUA = DefaultUserAgent()
	}
	req.Header.Set("User-Agent", strings.TrimSpace(fallbackUA))
	req.Header.Set("Accept", "*/*")
	for k, v := range headers {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		val := strings.TrimSpace(v)
		if strings.EqualFold(k, "Host") {
			if val != "" {
				req.Host = val
			}
			continue
		}
		req.Header.Set(k, val)
	}
}

// URLKind represents the auto-detected source type when a user pastes a URL.
type URLKind string

const (
	URLKindRemote        URLKind = "remote"
	URLKindXtreamList    URLKind = "xtream_playlist"
	URLKindXtreamChannel URLKind = "xtream_channel"
	URLKindSingleChannel URLKind = "single_channel"
)

// URLDetection holds auto-detected URL classification and prefill credentials.
type URLDetection struct {
	Kind      URLKind
	ServerURL string
	Username  string
	Password  string
	StreamID  string
	Title     string
}

var reXtreamLivePath = regexp.MustCompile(`^(.*?)/live/([^/]+)/([^/]+)/([^/]+)$`)

// DetectURL inspects a pasted URL to replicate APTV's smart import decision tree.
func DetectURL(rawURL string) URLDetection {
	raw := strings.TrimSpace(rawURL)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return URLDetection{Kind: URLKindRemote}
	}

	schemeLower := strings.ToLower(u.Scheme)
	// Non-HTTP stream protocols are always single channels.
	if schemeLower == "rtsp" || schemeLower == "rtmp" || schemeLower == "rtmps" || schemeLower == "rtp" || schemeLower == "udp" {
		return URLDetection{
			Kind:  URLKindSingleChannel,
			Title: guessTitleFromURL(u),
		}
	}

	// Format scheme + authority via url.URL.String so RFC 6874 IPv6 zone IDs re-escape '%' as '%25'.
	serverRoot := (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
	// Use EscapedPath so percent-encoded characters like %3F survive path.Clean/path.Dir.
	escapedRaw := u.EscapedPath()
	cleanPath := "/"
	if escapedRaw != "" {
		cleanPath = path.Clean(escapedRaw)
	}

	// 1. Xtream get.php?username=...&password=... (preserving service subpath such as /panel or /site%3Fgroup)
	if strings.HasSuffix(strings.ToLower(cleanPath), "/get.php") || strings.EqualFold(cleanPath, "get.php") {
		q := u.Query()
		user := strings.TrimSpace(q.Get("username"))
		pass := strings.TrimSpace(q.Get("password"))
		if user != "" && pass != "" {
			serverBase := serverRoot
			if dir := path.Dir(cleanPath); dir != "/" && dir != "." {
				serverBase += dir
			}
			return URLDetection{
				Kind:      URLKindXtreamList,
				ServerURL: serverBase,
				Username:  user,
				Password:  pass,
				Title:     u.Host,
			}
		}
	}

	// 2. Xtream single channel: [prefix]/live/{user}/{pass}/{stream_id}.ts|.m3u8
	if m := reXtreamLivePath.FindStringSubmatch(cleanPath); len(m) == 5 {
		serverBase := serverRoot
		if prefix := strings.TrimRight(m[1], "/"); prefix != "" {
			serverBase += prefix
		}
		user := m[2]
		if unesc, err := url.PathUnescape(user); err == nil {
			user = unesc
		}
		pass := m[3]
		if unesc, err := url.PathUnescape(pass); err == nil {
			pass = unesc
		}
		streamID := strings.TrimSuffix(m[4], path.Ext(m[4]))
		streamID, _ = url.PathUnescape(streamID)
		return URLDetection{
			Kind:      URLKindXtreamChannel,
			ServerURL: serverBase,
			Username:  user,
			Password:  pass,
			StreamID:  streamID,
			Title:     u.Host,
		}
	}

	// 3. Direct single media stream extension (.ts, .flv, .mp4, .mkv; note .m3u8 can be a single HLS stream).
	ext := strings.ToLower(path.Ext(cleanPath))
	switch ext {
	case ".ts", ".flv", ".mp4", ".mkv", ".m3u8":
		return URLDetection{
			Kind:  URLKindSingleChannel,
			Title: guessTitleFromURL(u),
		}
	}

	return URLDetection{
		Kind:  URLKindRemote,
		Title: guessTitleFromURL(u),
	}
}

func guessTitleFromURL(u *url.URL) string {
	base := path.Base(u.Path)
	if base != "" && base != "." && base != "/" {
		if ext := path.Ext(base); ext != "" {
			base = strings.TrimSuffix(base, ext)
		}
		if base != "" {
			return base
		}
	}
	return u.Host
}
