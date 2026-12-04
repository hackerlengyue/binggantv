package model

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/http/httpguts"
)

// Additional channel dictionary keys for split audio/video fusion and delay calibration (APTV Ch. 3.3 & 7.4).
const (
	KeyIsFusion          = "is-fusion"
	KeyFusionVideo       = "fusion-video"
	KeyFusionAudio       = "fusion-audio"
	KeyVideoDelay        = "video-delay"
	KeyAudioDelay        = "audio-delay"
	KeyStalkerPortal     = "stalker-portal"
	KeyStalkerMAC        = "stalker-mac"
	KeyStalkerEndpt      = "stalker-endpoint"
	KeyStalkerMediaType  = "stalker-media-type"
	KeyStalkerSeries     = "stalker-series"
	KeySourceProxyID     = "source-proxy-id"
	KeySourceDirectProxy = "source-direct-proxy"
	KeySourceConfigID    = "source-config-id"
	KeySourceEntryID     = "source-entry-id"
	KeyMergeSourceID     = "merge-source-id"
	KeyXtreamServer      = "xtream-server"
	KeyXtreamUser        = "xtream-user"
	KeyXtreamPass        = "xtream-pass"
	KeyXtreamTimezone    = "xtream-timezone"
	KeySkipGlobalHeaders = "skip-global-headers"
	KeyVODRating         = "vod-rating"
	KeyVODYear           = "vod-year"
	KeyVODAdded          = "vod-added"
	KeyVODPlot           = "vod-plot"
	KeyVODContainerExt   = "vod-container-ext"
)

// KeyForceBuiltinPlayer selects the built-in player for a channel.
const KeyForceBuiltinPlayer = "force-builtin-player"

// KeyHTTPUserAgentLiteral tells playback to send the captured User-Agent verbatim.
const KeyHTTPUserAgentLiteral = "http-user-agent-literal"

// UserProxy represents a named HTTP or SOCKS5 proxy server (APTV Ch. 3.4).
type UserProxy struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Type      string    `json:"type"` // "HTTP" or "SOCKS5"
	Host      string    `json:"host"`
	Port      string    `json:"port"`
	Username  string    `json:"username,omitempty"`
	Password  string    `json:"password,omitempty"`
	Seq       int64     `json:"seq"`
	CreatedAt time.Time `json:"createdAt"`
}

// URLString returns the full proxy URL string (including optional basic auth credentials).
// UserProxy.Host holds the canonical host literal (normalized once at input), so
// url.URL.String() escapes any stored IPv6 zone separator ('%' -> "%25") exactly once.
// An empty host names no proxy address, so URLString returns "" instead of a scheme-only
// "http://" string. The proxy type maps to its own scheme so SOCKS5H keeps its remote-DNS
// semantics and HTTPS is not silently downgraded to plaintext HTTP.
func (p UserProxy) URLString() string {
	host := strings.TrimSpace(p.Host)
	if host == "" {
		return ""
	}
	scheme := "http"
	switch strings.ToUpper(strings.TrimSpace(p.Type)) {
	case "HTTPS":
		scheme = "https"
	case "SOCKS5":
		scheme = "socks5"
	case "SOCKS5H":
		scheme = "socks5h"
	}
	port := strings.TrimSpace(p.Port)
	hostPort := host
	if port != "" {
		hostPort = net.JoinHostPort(strings.Trim(host, "[]"), port)
	} else if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		hostPort = "[" + host + "]"
	}
	u := &url.URL{
		Scheme: scheme,
		Host:   hostPort,
	}
	if p.Username != "" || p.Password != "" {
		u.User = url.UserPassword(p.Username, p.Password)
	}
	return u.String()
}

// PortInt parses Port as a positive integer (0 if empty/invalid).
func (p UserProxy) PortInt() int {
	n, err := strconv.Atoi(strings.TrimSpace(p.Port))
	if err != nil || n <= 0 || n > 65535 {
		return 0
	}
	return n
}

// DisplayName returns a user-friendly label for UI lists and dropdowns.
// Credentials never appear in the label. A pre-bracketed IPv6 host is
// normalized to a single bracket pair, mirroring URLString. net.JoinHostPort is
// only used when a port exists: with an empty port it appends a bare trailing
// colon, so a host-only proxy would be labelled "HTTP 127.0.0.1:".
func (p UserProxy) DisplayName() string {
	if n := strings.TrimSpace(p.Name); n != "" {
		return n
	}
	label := strings.ToUpper(strings.TrimSpace(p.Type))
	host := strings.Trim(strings.TrimSpace(p.Host), "[]")
	if port := strings.TrimSpace(p.Port); port != "" {
		return label + " " + net.JoinHostPort(host, port)
	}
	return strings.TrimSpace(label + " " + host)
}

// RecentlyPlay represents one recently played channel entry (APTV Ch. 3.3).
type RecentlyPlay struct {
	Key      string    `json:"key"`
	ConfigID string    `json:"configId,omitempty"`
	Channel  Channel   `json:"channel"`
	Seq      int64     `json:"seq"`
	PlayedAt time.Time `json:"playedAt"`
}

// PlaybackProgress persists resume positions for local video, quick play, or catchup sessions (APTV Ch. 7.7).
type PlaybackProgress struct {
	ID          string    `json:"id"`
	Kind        string    `json:"kind"` // "local", "network", "catchup"
	PositionSec float64   `json:"positionSec"`
	DurationSec float64   `json:"durationSec"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// FusionCalibration stores per-channel manual A/V sync delay compensation in milliseconds (APTV Ch. 7.4 & 13.11).
type FusionCalibration struct {
	ChannelKey   string    `json:"channelKey"`
	VideoDelayMs int       `json:"videoDelayMs"`
	AudioDelayMs int       `json:"audioDelayMs"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

// ConfigDeepLink holds parsed aptv:// URL scheme parameters (APTV Ch. 4.10).
type ConfigDeepLink struct {
	Action           string // "add", "play", "xtream", "stalker", "remote", "blank"
	Type             ConfigType
	Title            string
	URL              string
	Username         string
	Password         string
	MAC              string
	EPGURL           string
	UserAgent        string
	UserAgentLiteral bool
	Referer          string
	Headers          string
	// SensitiveHeaders holds validated Authorization and Cookie headers carried by
	// a play deep link. They are deliberately kept out of Headers so callers that
	// read Headers directly cannot apply them silently; opening playback must
	// obtain explicit recipient confirmation first.
	SensitiveHeaders string

	// Optional add-config prefill flags carried by the link (APTV Ch. 4.10).
	Proxy           string // HTTP/SOCKS5 proxy URL for this config
	HasProxy        bool   // whether the link supplied a non-empty proxy parameter
	AutoRefresh     bool   // refresh the source automatically when it is opened
	RefreshInterval int    // refresh interval in minutes (0 = leave the default)
	DisablePreview  bool   // never fetch preview images for this config
	DisableDelay    bool   // hide the delay badge for this config

	// Has* record whether the matching query parameter was present at all, so a
	// caller can tell an explicit `auto_refresh=0` (prefill the flag off) from an
	// omitted parameter (leave the target config's own value alone). BUG-165.
	HasAutoRefresh    bool
	HasDisablePreview bool
	HasDisableDelay   bool
}

// SensitiveHeaderNames returns the deduplicated header names present in
// SensitiveHeaders in their appearance order.
func (dl *ConfigDeepLink) SensitiveHeaderNames() []string {
	if dl == nil || strings.TrimSpace(dl.SensitiveHeaders) == "" {
		return nil
	}
	var names []string
	seen := make(map[string]struct{}, 2)
	for line := range strings.SplitSeq(dl.SensitiveHeaders, "\n") {
		name, _, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		lower := strings.ToLower(name)
		if name == "" {
			continue
		}
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		names = append(names, name)
	}
	return names
}

// PlayRequiresConfirmation reports whether opening a play deep link requires
// explicit recipient confirmation before applying link-supplied credentials or proxy.
func (dl *ConfigDeepLink) PlayRequiresConfirmation() bool {
	if dl == nil || dl.Action != "play" {
		return false
	}
	return strings.TrimSpace(dl.SensitiveHeaders) != "" || strings.TrimSpace(dl.Proxy) != ""
}

// ErrUnknownDeepLinkAction identifies a deep link with an unsupported action.
var ErrUnknownDeepLinkAction = errors.New("不支持的深链操作")

// ParseDeepLink parses an aptv:// or kankan:// deep link URL into prefill parameters.
// Supported forms:
//   - aptv://add?url=https://...&title=...&epg=...
//   - aptv://xtream?url=http://...&username=u&password=p&title=...
//   - aptv://stalker?url=http://...&mac=00:1A:79:...&title=...
//   - aptv://play?url=http://...&name=...&ua=...&referer=...
//   - aptv://blank?title=...   (blank config: no URL required)
//
// Any add form also accepts proxy, auto_refresh, refresh_interval, disable_preview and
// disable_delay prefill parameters.
//
// The scheme and action are case-insensitive (KANKAN://PLAY works). Header fields
// are validated before trimming, and other prefill fields have C0 and DEL stripped
// before they can be persisted or exported.
func ParseDeepLink(rawURL string) (*ConfigDeepLink, error) {
	if len(rawURL) > maxDeepLinkURLBytes {
		return nil, errors.New("无效深链地址：长度超过上限")
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		// Never wrap the *url.Error or echo rawURL: its message repeats the whole
		// link, and a link may carry credentials (userinfo, password parameters)
		// that would then reach the notice shown to the user and its logs.
		return nil, errors.New("无效深链地址：格式错误")
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "aptv", "binggantv", "kankan":
	case "http":
		return nil, errors.New("不支持的深链协议：http")
	case "https":
		return nil, errors.New("不支持的深链协议：https")
	case "mailto":
		return nil, errors.New("不支持的深链协议：mailto")
	default:
		return nil, errors.New("不支持的深链协议")
	}
	q, err := parseDeepLinkQuery(u.RawQuery)
	if err != nil {
		return nil, errors.New("无效深链地址：参数格式错误")
	}
	action := strings.ToLower(strings.TrimSpace(u.Host))
	if action == "" {
		action = strings.ToLower(strings.Trim(strings.TrimSpace(u.Path), "/"))
	}
	if action == "" {
		action = strings.ToLower(strings.Trim(strings.TrimSpace(u.Opaque), "/"))
	}
	switch action {
	case "", "add", "remote", "subscribe", "play", "blank", "xtream", "stalker":
	default:
		return nil, ErrUnknownDeepLinkAction
	}
	title := firstQuery(q, "title", "name")
	ua := firstRawDeepLinkQuery(q, "ua", "userAgent", "user-agent")
	referer := firstRawDeepLinkQuery(q, "referer", "referrer")
	if len(title) > maxDeepLinkTitleBytes || len(ua) > maxDeepLinkUABytes || len(referer) > maxDeepLinkRefererBytes {
		return nil, errors.New("无效深链地址：参数长度超过上限")
	}
	safeHeaders, sensitiveHeaders := sanitizeDeepLinkHeadersWithSensitive(strings.Join(q["headers"], "\n"))
	rawProxy := strings.TrimSpace(firstQuery(q, "proxy", "httpProxy", "http_proxy", "socks5", "socks5Proxy", "socks5_proxy"))
	dl := &ConfigDeepLink{
		Action:          action,
		Title:           title,
		URL:             strings.TrimSpace(firstQuery(q, "url", "remoteUrl", "server", "portal")),
		Username:        strings.TrimSpace(firstQuery(q, "username", "user")),
		Password:        strings.TrimSpace(firstQuery(q, "password", "pass")),
		MAC:             strings.TrimSpace(firstQuery(q, "mac")),
		EPGURL:          strings.TrimSpace(firstQuery(q, "epg", "epgUrl", "epg_url")),
		UserAgent:       sanitizeDeepLinkHeaderValue(ua),
		Referer:         sanitizeDeepLinkHeaderValue(referer),
		Headers:         safeHeaders,
		Proxy:           rawProxy,
		HasProxy:        rawProxy != "",
		AutoRefresh:     parseDeepLinkBool(firstQuery(q, "auto_refresh", "autoRefresh", "auto-refresh")),
		RefreshInterval: parseDeepLinkMinutes(firstQuery(q, "refresh_interval", "refreshInterval", "refresh-interval")),
		DisablePreview:  parseDeepLinkBool(firstQuery(q, "disable_preview", "disablePreview", "disable-preview", "no_preview", "noPreview")),
		DisableDelay:    parseDeepLinkBool(firstQuery(q, "disable_delay", "disableDelay", "disable-delay", "hide_delay", "hideDelay")),
	}
	// Presence is tracked on the raw query keys, independently of what the value
	// parses to, so `auto_refresh=` or `auto_refresh=0` still count as explicit.
	dl.HasAutoRefresh = deepLinkQueryPresent(q, "auto_refresh", "autoRefresh", "auto-refresh")
	dl.HasDisablePreview = deepLinkQueryPresent(q, "disable_preview", "disablePreview", "disable-preview", "no_preview", "noPreview")
	dl.HasDisableDelay = deepLinkQueryPresent(q, "disable_delay", "disableDelay", "disable-delay", "hide_delay", "hideDelay")
	typeParam := strings.ToLower(firstQuery(q, "type"))
	// play keeps precedence over every add-shape action, exactly as before; blank is the only
	// add shape that does not need a source URL.
	switch {
	case action == "play" || typeParam == "play":
		dl.Action = "play"
		dl.UserAgentLiteral = parseDeepLinkBool(firstQuery(q, "ua_literal"))
		dl.SensitiveHeaders = sensitiveHeaders
		if dl.URL == "" {
			return nil, errors.New("深链缺少播放地址 url")
		}
	case action == "blank" || typeParam == "blank":
		// A blank config is created without a source, so it deliberately needs no URL.
		dl.Action = "blank"
		dl.Type = ConfigTypeBlank
	case action == "xtream" || typeParam == "xtream" || (dl.Username != "" && dl.Password != ""):
		dl.Action = "xtream"
		dl.Type = ConfigTypeXtream
	case action == "stalker" || typeParam == "stalker" || dl.MAC != "":
		dl.Action = "stalker"
		dl.Type = ConfigTypeStalker
	default:
		dl.Action = "remote"
		dl.Type = ConfigTypeRemote
	}
	if dl.URL == "" && dl.Action != "blank" {
		return nil, errors.New("深链缺少目标地址 url")
	}
	// Playback validates stream URLs and shows its own fixed refusal message.
	if dl.URL != "" && dl.Action != "play" && !validDeepLinkEndpoint(dl.URL, "http", "https") {
		return nil, errors.New("无效深链地址：目标地址格式错误")
	}
	// Ignore invalid optional prefill values so a valid source can still open.
	if !validDeepLinkEndpoint(dl.EPGURL, "http", "https") {
		dl.EPGURL = ""
	}
	if !validDeepLinkProxyEndpoint(dl.Proxy) {
		dl.Proxy = ""
	}
	return dl, nil
}

func validDeepLinkProxyEndpoint(raw string) bool {
	if !validDeepLinkEndpoint(raw, "http", "https", "socks5", "socks5h") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return (u.Path == "" || u.Path == "/") && u.RawPath == "" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && u.Opaque == ""
}

func validDeepLinkEndpoint(raw string, allowedSchemes ...string) bool {
	if raw == "" || strings.ContainsRune(raw, '\\') ||
		strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || !slices.Contains(allowedSchemes, u.Scheme) || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if strings.ContainsRune(u.Host, '\\') ||
		strings.ContainsFunc(u.Host, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return false
	}
	if strings.HasPrefix(u.Host, "[") || strings.ContainsAny(u.Host, "[]") || strings.Contains(u.Hostname(), ":") {
		if !strings.HasPrefix(u.Host, "[") {
			return false
		}
		ip, err := netip.ParseAddr(u.Hostname())
		if err != nil || !ip.Is6() {
			return false
		}
		normalized := *u
		NormalizeURLSchemeHost(&normalized)
		if !canonicalURLRoundTrips(normalized.String()) {
			return false
		}
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n <= 0 || n > 65535 {
			return false
		}
	}
	_, err = url.QueryUnescape(u.RawQuery)
	return err == nil
}

// parseDeepLinkBool reads a boolean prefill flag: "1", "true", "yes" and "on" (any case)
// mean true; anything else (including an absent parameter) means false.
func parseDeepLinkBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// parseDeepLinkMinutes reads a positive refresh interval in minutes. Invalid, zero or
// absurd values are ignored so the caller keeps the config's default interval.
func parseDeepLinkMinutes(v string) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n <= 0 || n > 60*24*365 {
		return 0
	}
	return n
}

const (
	maxDeepLinkURLBytes     = 32 << 10
	maxDeepLinkTitleBytes   = 1 << 10
	maxDeepLinkUABytes      = 2 << 10
	maxDeepLinkRefererBytes = 4 << 10
)

func parseDeepLinkQuery(raw string) (url.Values, error) {
	q := make(url.Values)
	for part := range strings.SplitSeq(raw, "&") {
		if part == "" {
			continue
		}
		if strings.ContainsRune(part, ';') {
			return nil, errors.New("invalid query separator")
		}
		key, value, _ := strings.Cut(part, "=")
		key, err := url.QueryUnescape(key)
		if err != nil {
			return nil, err
		}
		key = strings.ToLower(key)
		unescape := url.QueryUnescape
		switch key {
		case "url", "remoteurl", "server", "portal", "epg", "epgurl", "epg_url", "referer", "referrer",
			"proxy", "httpproxy", "http_proxy", "socks5", "socks5proxy", "socks5_proxy":
			// URL values use RFC 3986 escaping. Keep form decoding for
			// legacy text values where a bare plus could be a space.
			unescape = url.PathUnescape
		case "header":
			key = "headers"
		}
		value, err = unescape(value)
		if err != nil {
			return nil, err
		}
		q.Add(key, value)
	}
	return q, nil
}

func firstQuery(q url.Values, keys ...string) string {
	for _, k := range keys {
		for _, raw := range q[strings.ToLower(k)] {
			if v := strings.TrimSpace(stripDeepLinkControls(raw)); v != "" {
				return v
			}
		}
	}
	return ""
}

func firstRawDeepLinkQuery(q url.Values, keys ...string) string {
	for _, k := range keys {
		for _, v := range q[strings.ToLower(k)] {
			if strings.Trim(v, " ") != "" {
				return v
			}
		}
	}
	return ""
}

// deepLinkQueryPresent reports whether any of keys appears in the query, even with an
// empty value. firstQuery drops blank values, and parseDeepLinkBool returns false
// for both an explicit off value and an omitted flag.
func deepLinkQueryPresent(q url.Values, keys ...string) bool {
	for _, k := range keys {
		if _, ok := q[strings.ToLower(k)]; ok {
			return true
		}
	}
	return false
}

// deepLinkHeaderLimits bound the header block a deep link may prefill: a link arrives from
// another app and its headers end up in plain-text exports, so it may not carry an
// unbounded number of lines or bytes.
const (
	maxDeepLinkHeaders     = 16
	maxDeepLinkHeaderBytes = 4096
)

// deepLinkHardForbiddenHeaders are unconditionally dropped at the parser boundary.
// A deep link decides where a request goes, so it must never set Host, proxy auth,
// or connection/framing headers.
var deepLinkHardForbiddenHeaders = map[string]struct{}{
	"host":                {},
	"proxy-authorization": {},
	"content-length":      {},
	"transfer-encoding":   {},
	"connection":          {},
	"keep-alive":          {},
	"proxy-connection":    {},
	"te":                  {},
	"trailer":             {},
	"upgrade":             {},
}

// deepLinkConfirmationHeaders are credential headers that are never placed into
// ConfigDeepLink.Headers; for play deep links they are quarantined into
// ConfigDeepLink.SensitiveHeaders and require explicit recipient confirmation.
var deepLinkConfirmationHeaders = map[string]struct{}{
	"authorization": {},
	"cookie":        {},
}

// deepLinkForbiddenHeaders are dropped from ConfigDeepLink.Headers at the parser boundary.
var deepLinkForbiddenHeaders = map[string]struct{}{
	"host":                {},
	"authorization":       {},
	"proxy-authorization": {},
	"cookie":              {},
	"content-length":      {},
	"transfer-encoding":   {},
	"connection":          {},
	"keep-alive":          {},
	"proxy-connection":    {},
	"te":                  {},
	"trailer":             {},
	"upgrade":             {},
}

// IsDeepLinkHardForbiddenHeader reports whether a header is unconditionally
// rejected by deep-link parsing even after recipient confirmation.
func IsDeepLinkHardForbiddenHeader(name string) bool {
	_, ok := deepLinkHardForbiddenHeaders[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// IsDeepLinkConfirmationHeader reports whether a header (Authorization or Cookie)
// is quarantined for explicit recipient confirmation on play deep links.
func IsDeepLinkConfirmationHeader(name string) bool {
	_, ok := deepLinkConfirmationHeaders[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// Deep links reject every control byte in header values, including HTAB, which
// httpguts allows as HTTP whitespace.
func sanitizeDeepLinkHeaderValue(v string) string {
	if strings.Contains(v, "\t") || !httpguts.ValidHeaderFieldValue(v) {
		return ""
	}
	return strings.Trim(v, " ")
}

// sanitizeDeepLinkHeaders filters a deep-link header block, keeping at most
// maxDeepLinkHeaders well-formed lines and maxDeepLinkHeaderBytes bytes. Lines with an invalid
// name or value, control bytes, or one of deepLinkForbiddenHeaders are dropped whole rather
// than rewritten, so a rejected line never leaves a fragment behind.
func sanitizeDeepLinkHeaders(raw string) string {
	safe, _ := sanitizeDeepLinkHeadersWithSensitive(raw)
	return safe
}

func sanitizeDeepLinkHeadersWithSensitive(raw string) (string, string) {
	const maxSensitiveHeaders = 4
	var headers strings.Builder
	var sensitive strings.Builder
	count := 0
	safeFull := false
	sensCount := 0
	sensFull := false
	for raw != "" && (!safeFull || !sensFull) {
		line, rest, separated := strings.Cut(raw, "\n")
		raw = rest
		if separated {
			line = strings.TrimSuffix(line, "\r")
		}
		if line == "" || line[0] == ' ' || line[0] == '\t' {
			continue
		}
		name, value, ok := strings.Cut(line, ":")
		name = strings.TrimRight(name, " ")
		if !ok || !httpguts.ValidHeaderFieldName(name) {
			continue
		}
		lowerName := strings.ToLower(name)
		if _, hardForbidden := deepLinkHardForbiddenHeaders[lowerName]; hardForbidden {
			continue
		}
		value = sanitizeDeepLinkHeaderValue(value)
		if value == "" {
			continue
		}
		if _, confirmOnly := deepLinkConfirmationHeaders[lowerName]; confirmOnly {
			if sensFull || sensCount >= maxSensitiveHeaders {
				sensFull = true
				continue
			}
			separatorBytes := 0
			if sensCount > 0 {
				separatorBytes = 1
			}
			if sensitive.Len()+separatorBytes+len(name)+len(": ")+len(value) > maxDeepLinkHeaderBytes {
				sensFull = true
				continue
			}
			if sensCount > 0 {
				sensitive.WriteByte('\n')
			}
			sensitive.WriteString(name)
			sensitive.WriteString(": ")
			sensitive.WriteString(value)
			sensCount++
			continue
		}
		if safeFull || count >= maxDeepLinkHeaders {
			safeFull = true
			continue
		}
		separatorBytes := 0
		if count > 0 {
			separatorBytes = 1
		}
		if headers.Len()+separatorBytes+len(name)+len(": ")+len(value) > maxDeepLinkHeaderBytes {
			safeFull = true
			continue
		}
		if count > 0 {
			headers.WriteByte('\n')
		}
		headers.WriteString(name)
		headers.WriteString(": ")
		headers.WriteString(value)
		count++
	}
	return headers.String(), sensitive.String()
}

// stripDeepLinkControls removes raw C0 control bytes (0x00–0x1F) and DEL (0x7F) from a
// percent-decoded query value. It is applied before trimming so that stripping cannot
// expose new untrimmed whitespace. Bytes >= 0x80 pass through untouched, so multi-byte
// UTF-8 sequences and invalid UTF-8 are never rewritten.
func stripDeepLinkControls(s string) string {
	i := 0
	for i < len(s) && s[i] >= 0x20 && s[i] != 0x7f {
		i++
	}
	if i == len(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	b.WriteString(s[:i])
	for ; i < len(s); i++ {
		if c := s[i]; c >= 0x20 && c != 0x7f {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// Share-link export errors. They are deliberately constant and mention no
// URL or credential: a notice/toast shows the whole message and may read it
// aloud.
var (
	// ErrDeepLinkUnsupportedConfig identifies an add-config type that has no
	// public aptv:// form (local, merge, like, all).
	ErrDeepLinkUnsupportedConfig = errors.New("该配置类型不支持生成分享链接")
	// ErrDeepLinkUnsupportedChannel identifies an internal-only channel
	// (Stalker command or fused A/V) that another app cannot open.
	ErrDeepLinkUnsupportedChannel = errors.New("该频道不支持生成分享链接")
	// ErrDeepLinkLocalMedia identifies a local file or path that must not be
	// sent to another device.
	ErrDeepLinkLocalMedia = errors.New("该频道是本地文件，无法生成分享链接")
	// ErrDeepLinkNoChannelURL identifies a channel without a playable URL.
	ErrDeepLinkNoChannelURL = errors.New("该频道没有可分享的播放地址")
	// ErrDeepLinkShareInvalid identifies a value that would corrupt the link
	// (control characters, invalid headers, or a link the parser refuses).
	ErrDeepLinkShareInvalid = errors.New("分享链接包含无效内容")
)

// sharedStreamSchemes mirrors the parser's supported live-stream schemes.
var sharedStreamSchemes = []string{
	"http", "https", "rtp", "rtsp", "rtsps", "rtmp", "rtmps", "udp", "mms", "mmsh", "mmst", "srt",
}

// ShareDeepLinkReport captures the generated deep link alongside an accurate
// accounting of settings that were omitted, unsupported on open, or require
// explicit recipient confirmation.
type ShareDeepLinkReport struct {
	URL                       string
	OmittedHeaders            []string
	UnsupportedHeaders        []string
	ConfirmationHeaders       []string
	OmittedURLCredentials     bool
	OmittedAccountCredentials bool
	OmittedProxyCredentials   bool
	ProxyConfirmation         bool
	ProxyIgnoredOnOpen        bool
	DirectProxyOmitted        bool
	InvalidProxyOmitted       bool
}

// HasNotices reports whether any setting was omitted, unsupported, or requires
// recipient confirmation on open.
func (r ShareDeepLinkReport) HasNotices() bool {
	return len(r.OmittedHeaders) > 0 ||
		len(r.UnsupportedHeaders) > 0 ||
		len(r.ConfirmationHeaders) > 0 ||
		r.OmittedURLCredentials ||
		r.OmittedAccountCredentials ||
		r.OmittedProxyCredentials ||
		r.ProxyConfirmation ||
		r.ProxyIgnoredOnOpen ||
		r.DirectProxyOmitted ||
		r.InvalidProxyOmitted
}

// FormatConfigDeepLink serializes a config into an aptv:// share link.
// ConfigTypeLocal, ConfigTypeMerge, ConfigTypeLike and ConfigTypeAll have no
// public form and are rejected.
//
// includeSecrets must stay false by default: username/password/MAC values,
// URL and proxy userinfo, and credential headers are removed before the link
// is emitted. Every returned link has already passed ParseDeepLink.
func FormatConfigDeepLink(cfg *Config, includeSecrets bool) (string, error) {
	return FormatConfigDeepLinkWithProxy(cfg, "", includeSecrets)
}

// FormatConfigDeepLinkWithProxy is FormatConfigDeepLink with an explicit proxy
// URL (resolved by the caller from a named proxy). The proxy userinfo follows
// the same includeSecrets rule as every other credential.
func FormatConfigDeepLinkWithProxy(cfg *Config, proxyURL string, includeSecrets bool) (string, error) {
	rep, err := InspectConfigDeepLinkWithProxy(cfg, proxyURL, includeSecrets)
	if err != nil {
		return "", err
	}
	return rep.URL, nil
}

// InspectConfigDeepLinkWithProxy serializes cfg and reports every setting that
// was omitted or will be ignored when opened.
func InspectConfigDeepLinkWithProxy(cfg *Config, proxyURL string, includeSecrets bool) (ShareDeepLinkReport, error) {
	var rep ShareDeepLinkReport
	if cfg == nil {
		return rep, ErrDeepLinkUnsupportedConfig
	}
	title := strings.TrimSpace(cfg.Title)
	if title == "" {
		title = DefaultUntitledChannel
	}
	if hasDeepLinkControls(title) {
		return rep, ErrDeepLinkShareInvalid
	}
	q := url.Values{}
	q.Set("title", title)
	action := ""
	switch cfg.Type {
	case ConfigTypeRemote:
		action = "add"
	case ConfigTypeXtream:
		action = "xtream"
		if includeSecrets {
			if v := strings.TrimSpace(cfg.Username); v != "" {
				if hasDeepLinkControls(v) {
					return rep, ErrDeepLinkShareInvalid
				}
				q.Set("username", v)
			}
			if v := strings.TrimSpace(cfg.Password); v != "" {
				if hasDeepLinkControls(v) {
					return rep, ErrDeepLinkShareInvalid
				}
				q.Set("password", v)
			}
		} else if strings.TrimSpace(cfg.Username) != "" || strings.TrimSpace(cfg.Password) != "" {
			rep.OmittedAccountCredentials = true
		}
	case ConfigTypeStalker:
		action = "stalker"
		// Stalker stores its MAC in Password (see Config.Password).
		if includeSecrets {
			if mac := strings.TrimSpace(cfg.Password); mac != "" {
				if hasDeepLinkControls(mac) {
					return rep, ErrDeepLinkShareInvalid
				}
				q.Set("mac", mac)
			}
		} else if strings.TrimSpace(cfg.Password) != "" {
			rep.OmittedAccountCredentials = true
		}
	case ConfigTypeBlank:
		action = "blank"
	default:
		return rep, ErrDeepLinkUnsupportedConfig
	}
	var hdrMeta shareHeaderExportMeta
	if cfg.Type != ConfigTypeBlank {
		var err error
		hdrMeta, err = setShareConfigSourceFields(q, cfg, includeSecrets, &rep)
		if err != nil {
			return rep, err
		}
	}
	// The parser accepts a proxy prefill on every add shape, so a named-proxy
	// selection travels with Xtream, Stalker and blank links too.
	rawProxy := strings.TrimSpace(proxyURL)
	if rawProxy != "" {
		if proxy := shareProxyURL(rawProxy, includeSecrets); proxy != "" {
			q.Set("proxy", proxy)
			if !includeSecrets && ShareURLHasEmbeddedSecrets(rawProxy) {
				rep.OmittedProxyCredentials = true
			}
		} else {
			rep.InvalidProxyOmitted = true
		}
	} else if cfg.DirectProxy() {
		rep.DirectProxyOmitted = true
	}
	out, dl, err := finalizeShareDeepLink("aptv://"+action+"?"+encodeShareQuery(q), cfg.Type)
	if err != nil {
		return rep, err
	}
	rep.URL = out
	reconcileShareHeaderReport(&rep, hdrMeta, dl, false)
	if rawProxy != "" && !rep.InvalidProxyOmitted {
		if dl.Proxy == "" {
			rep.InvalidProxyOmitted = true
		} else {
			rep.ProxyIgnoredOnOpen = true
		}
	}
	return rep, nil
}

func setShareConfigSourceFields(q url.Values, cfg *Config, includeSecrets bool, rep *ShareDeepLinkReport) (shareHeaderExportMeta, error) {
	u, err := shareEndpointURL(cfg.RemoteURL, false, includeSecrets)
	if err != nil {
		return shareHeaderExportMeta{}, err
	}
	if !includeSecrets && ShareURLHasEmbeddedSecrets(cfg.RemoteURL) {
		rep.OmittedURLCredentials = true
	}
	q.Set("url", u)
	if epg := firstShareEPG(cfg, includeSecrets); epg != "" {
		q.Set("epg", epg)
	}
	if !includeSecrets {
		if ShareURLHasEmbeddedSecrets(cfg.EPGURL) {
			rep.OmittedURLCredentials = true
		} else {
			for _, candidate := range cfg.URLTvgs {
				if ShareURLHasEmbeddedSecrets(candidate) {
					rep.OmittedURLCredentials = true
					break
				}
			}
		}
	}
	ua, referer, headers, meta, err := shareConfigHeaders(cfg.Headers, includeSecrets)
	if err != nil {
		return shareHeaderExportMeta{}, err
	}
	if !includeSecrets && ShareURLHasEmbeddedSecrets(referer) {
		rep.OmittedURLCredentials = true
	}
	setShareHeaderFields(q, ua, referer, headers, includeSecrets)
	for key, enabled := range map[string]bool{
		"auto_refresh": cfg.AutoRefresh,
		"no_preview":   cfg.NoPreview,
		"hide_delay":   cfg.HideDelay,
	} {
		if enabled {
			q.Set(key, "1")
		} else {
			q.Set(key, "0")
		}
	}
	if cfg.RefreshInterval > 0 {
		q.Set("refresh_interval", strconv.Itoa(cfg.RefreshInterval))
	}
	return meta, nil
}

func encodeShareQuery(q url.Values) string {
	return strings.ReplaceAll(q.Encode(), "+", "%20")
}

// FormatChannelPlayDeepLink serializes one channel into an aptv://play link.
// Local files, internal-only Stalker commands, fused A/V channels, and
// channels without a supported network URL are rejected.
func FormatChannelPlayDeepLink(ch Channel, includeSecrets bool) (string, error) {
	rep, err := InspectChannelPlayDeepLink(ch, includeSecrets)
	if err != nil {
		return "", err
	}
	return rep.URL, nil
}

// InspectChannelPlayDeepLink serializes one channel into an aptv://play link and
// verifies every emitted header and proxy against ParseDeepLink so callers can
// accurately surface omitted, unsupported, or confirmation-gated settings.
func InspectChannelPlayDeepLink(ch Channel, includeSecrets bool) (ShareDeepLinkReport, error) {
	var rep ShareDeepLinkReport
	if len(ch) == 0 {
		return rep, ErrDeepLinkUnsupportedChannel
	}
	if strings.TrimSpace(ch[KeyStalkerCmd]) != "" ||
		strings.TrimSpace(ch[KeyStalkerPortal]) != "" ||
		strings.TrimSpace(ch[KeyStalkerEndpt]) != "" ||
		strings.TrimSpace(ch[KeyStalkerMediaType]) != "" ||
		strings.TrimSpace(ch[KeyStalkerMAC]) != "" ||
		strings.TrimSpace(ch[KeyStalkerSeries]) != "" ||
		shareTruthy(ch[KeyIsFusion]) {
		return rep, ErrDeepLinkUnsupportedChannel
	}
	title := ch.Name()
	if hasDeepLinkControls(title) {
		return rep, ErrDeepLinkShareInvalid
	}
	u, err := shareEndpointURL(ch.URL(), true, includeSecrets)
	if err != nil {
		return rep, err
	}
	if !includeSecrets && ShareURLHasEmbeddedSecrets(ch.URL()) {
		rep.OmittedURLCredentials = true
	}
	q := url.Values{}
	q.Set("url", u)
	q.Set("title", title)
	ua := strings.TrimSpace(ch[KeyHTTPUserAgent])
	referer := strings.TrimSpace(ch[KeyHTTPReferrer])
	if hasDeepLinkControls(ua) || hasDeepLinkControls(referer) {
		return rep, ErrDeepLinkShareInvalid
	}
	if !includeSecrets && ShareURLHasEmbeddedSecrets(referer) {
		rep.OmittedURLCredentials = true
	}
	headers, hdrMeta, err := shareHeaderBlock(ch[KeyHTTPHeader], includeSecrets, true)
	if err != nil {
		return rep, err
	}
	setShareHeaderFields(q, ua, referer, headers, includeSecrets)
	if ch[KeyHTTPUserAgentLiteral] == "1" {
		q.Set("ua_literal", "1")
	}
	proxyType, rawProxy := "", strings.TrimSpace(ch[KeySOCKS5Proxy])
	if rawProxy != "" {
		proxyType = "SOCKS5"
	} else if hp := strings.TrimSpace(ch[KeyHTTPProxy]); hp != "" {
		proxyType = "HTTP"
		rawProxy = hp
	}
	if rawProxy != "" {
		if v := shareProxyURLWithType(proxyType, rawProxy, includeSecrets); v != "" {
			q.Set("proxy", v)
			if !includeSecrets && ShareProxyHasEmbeddedSecrets(proxyType, rawProxy) {
				rep.OmittedProxyCredentials = true
			}
		} else {
			rep.InvalidProxyOmitted = true
		}
	} else if strings.TrimSpace(ch[KeySourceDirectProxy]) == "1" {
		rep.DirectProxyOmitted = true
	}
	out, dl, err := finalizeShareDeepLink("aptv://play?"+encodeShareQuery(q), "")
	if err != nil {
		return rep, err
	}
	rep.URL = out
	reconcileShareHeaderReport(&rep, hdrMeta, dl, true)
	if rawProxy != "" && !rep.InvalidProxyOmitted {
		if dl.Proxy == "" {
			rep.InvalidProxyOmitted = true
		} else {
			rep.ProxyConfirmation = true
		}
	}
	return rep, nil
}

// shareEndpointURL validates and normalizes a URL that will travel inside a
// share link. When allowStream is true any supported live-stream scheme is
// accepted; otherwise the URL must be http(s). Embedded credentials are removed
// unless includeSecrets is true.
func shareEndpointURL(raw string, allowStream, includeSecrets bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ErrDeepLinkNoChannelURL
	}
	if hasDeepLinkControls(raw) {
		return "", ErrDeepLinkShareInvalid
	}
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "file:") || strings.HasPrefix(raw, "/") ||
		(len(raw) >= 2 && raw[1] == ':' && !strings.Contains(raw, "://")) {
		return "", ErrDeepLinkLocalMedia
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		if !allowStream {
			return "", ErrDeepLinkShareInvalid
		}
		return "", ErrDeepLinkLocalMedia
	}
	scheme := strings.ToLower(u.Scheme)
	allowed := false
	if allowStream {
		allowed = slices.Contains(sharedStreamSchemes, scheme)
	} else {
		allowed = scheme == "http" || scheme == "https"
	}
	if !allowed {
		return "", ErrDeepLinkLocalMedia
	}
	if !includeSecrets {
		redactShareURL(u)
	}
	return u.String(), nil
}

// ShareURLHasEmbeddedSecrets reports whether a URL contains credentials that
// a share link omits by default.
func ShareURLHasEmbeddedSecrets(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && redactShareURL(u)
}

func redactShareURL(u *url.URL) bool {
	changed := u.User != nil
	u.User = nil
	path := u.EscapedPath()
	if masked := RedactXtreamStreamPath(path); masked != path {
		u.Path, _ = url.PathUnescape(masked)
		u.RawPath = masked
		changed = true
	}
	if u.RawQuery == "" {
		return changed
	}

	// Keep raw encoding and order for noncredential parameters.
	params := strings.Split(u.RawQuery, "&")
	kept := slices.DeleteFunc(params, shareQueryParamHasSecret)
	if len(kept) != len(params) {
		u.RawQuery = strings.Join(kept, "&")
		u.ForceQuery = false
		changed = true
	}
	return changed
}

func shareQueryParamHasSecret(param string) bool {
	// Some providers treat a bare semicolon as a query delimiter.
	for field := range strings.SplitSeq(param, ";") {
		key, _, _ := strings.Cut(field, "=")
		key, err := url.QueryUnescape(key)
		if err != nil {
			continue
		}
		if IsSensitiveURLQueryKey(key) {
			return true
		}
	}
	return false
}

// IsSensitiveURLQueryKey reports whether a decoded query key identifies an
// account or carries credentials that should stay out of exports and history.
func IsSensitiveURLQueryKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "username", "user", "password", "pass", "passwd", "pwd", "mac",
		"token", "access_token", "refresh_token", "id_token", "auth_token", "auth",
		"key", "api_key", "apikey", "api-key", "access_key", "access-key",
		"secret", "client_secret", "private_key", "sig", "signature",
		"session", "cookie", "ticket", "credential":
		return true
	default:
		return false
	}
}

// RedactXtreamStreamPath masks the username and password in an escaped
// Xtream media path, keeping the path prefix, media ID and playback window.
func RedactXtreamStreamPath(path string) string {
	segments := strings.Split(path, "/")
	end := len(segments)
	for end > 0 && segments[end-1] == "" {
		end--
	}

	// Locate markers by suffix length because panel paths and credentials
	// can themselves contain segments named after the routes.
	stream, shift := end-4, end-6
	streamRoute := false
	if stream >= 1 {
		marker, _ := url.PathUnescape(segments[stream])
		switch strings.ToLower(marker) {
		case "live", "movie", "series":
			streamRoute = true
		}
	}
	if shift >= 1 {
		marker, _ := url.PathUnescape(segments[shift])
		if strings.EqualFold(marker, "timeshift") {
			// When both markers are present, check the timeshift window before
			// treating a panel prefix as a second credential-bearing route.
			duration, durErr := strconv.ParseUint(segments[shift+3], 10, 64)
			start, _ := url.PathUnescape(segments[shift+4])
			_, timeErr := time.Parse("2006-01-02:15-04", start)
			_, unixErr := strconv.ParseUint(start, 10, 64)
			if !streamRoute || (durErr == nil && duration > 0 && (timeErr == nil || unixErr == nil)) {
				segments[shift+1], segments[shift+2] = "REDACTED", "REDACTED"
				if !streamRoute {
					return strings.Join(segments, "/")
				}
			}
		}
	}
	if streamRoute {
		segments[stream+1], segments[stream+2] = "REDACTED", "REDACTED"
		return strings.Join(segments, "/")
	}
	// Older provider URLs may carry additional path segments after the credentials.
	changed := false
	for i := 1; i+2 < end; i++ {
		segment, _ := url.PathUnescape(segments[i])
		if strings.EqualFold(segment, "live") || strings.EqualFold(segment, "timeshift") ||
			strings.EqualFold(segment, "movie") || strings.EqualFold(segment, "series") {
			segments[i+1], segments[i+2] = "REDACTED", "REDACTED"
			changed = true
			i += 2
		}
	}
	if changed {
		return strings.Join(segments, "/")
	}
	return path
}

// normalizeShareProxyURL normalizes a channel or config proxy address for share
// link export using the same scheme and validation rules as playback's
// source.ParseProxyURL: when proxyType is HTTP/HTTPS/SOCKS5/SOCKS5H, bare
// host:port (or [ipv6]:port) gets that scheme, conflicting protocol families
// are rejected, and SOCKS5 requires a port.
func normalizeShareProxyURL(proxyType, raw string) (string, bool) {
	addr := strings.TrimSpace(raw)
	if addr == "" || hasDeepLinkControls(addr) || strings.ContainsAny(addr, " \t\r\n") {
		return "", false
	}
	pt := strings.ToUpper(strings.TrimSpace(proxyType))
	full := addr
	if !strings.Contains(full, "://") {
		if pt == "" {
			return "", false
		}
		defaultScheme := "http"
		switch pt {
		case "HTTPS", "SOCKS5", "SOCKS5H":
			defaultScheme = strings.ToLower(pt)
		}
		full = defaultScheme + "://" + full
	}
	u, err := url.Parse(full)
	if err != nil || u.Host == "" || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return "", false
	}
	if (u.Path != "" && u.Path != "/") || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return "", false
	}
	schemeLower := strings.ToLower(u.Scheme)
	switch schemeLower {
	case "http", "https", "socks5", "socks5h":
	default:
		return "", false
	}
	switch pt {
	case "SOCKS5", "SOCKS5H":
		if schemeLower != "socks5" && schemeLower != "socks5h" {
			return "", false
		}
	case "HTTP", "HTTPS":
		if schemeLower != "http" && schemeLower != "https" {
			return "", false
		}
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n <= 0 || n > 65535 {
			return "", false
		}
	} else if pt != "" && strings.HasPrefix(schemeLower, "socks5") {
		return "", false
	}
	return u.String(), true
}

func shareProxyURLWithType(proxyType, raw string, includeSecrets bool) string {
	norm, ok := normalizeShareProxyURL(proxyType, raw)
	if !ok {
		return ""
	}
	u, err := url.Parse(norm)
	if err != nil {
		return ""
	}
	if !includeSecrets {
		redactShareURL(u)
	}
	return u.String()
}

func shareProxyURL(raw string, includeSecrets bool) string {
	return shareProxyURLWithType("", raw, includeSecrets)
}

// ShareProxyHasEmbeddedSecrets reports whether a proxy field (bare host:port
// or full URL) carries embedded credentials that a default share link omits.
func ShareProxyHasEmbeddedSecrets(proxyType, raw string) bool {
	norm, ok := normalizeShareProxyURL(proxyType, raw)
	if !ok {
		return false
	}
	return ShareURLHasEmbeddedSecrets(norm)
}

type shareHeaderExportMeta struct {
	emitted     []string
	omitted     []string
	unsupported []string
}

func appendUniqueHeaderName(dst []string, name string) []string {
	name = strings.TrimSpace(name)
	if name == "" {
		return dst
	}
	for _, existing := range dst {
		if strings.EqualFold(existing, name) {
			return dst
		}
	}
	return append(dst, name)
}

func parseHeaderBlockNames(block string) map[string]struct{} {
	out := make(map[string]struct{})
	for line := range strings.SplitSeq(block, "\n") {
		name, _, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if key := strings.ToLower(strings.TrimSpace(name)); key != "" {
			out[key] = struct{}{}
		}
	}
	return out
}

func reconcileShareHeaderReport(rep *ShareDeepLinkReport, meta shareHeaderExportMeta, dl *ConfigDeepLink, forPlay bool) {
	for _, name := range meta.omitted {
		rep.OmittedHeaders = appendUniqueHeaderName(rep.OmittedHeaders, name)
	}
	for _, name := range meta.unsupported {
		rep.UnsupportedHeaders = appendUniqueHeaderName(rep.UnsupportedHeaders, name)
	}
	parsedSafe := parseHeaderBlockNames(dl.Headers)
	parsedSensitive := parseHeaderBlockNames(dl.SensitiveHeaders)
	for _, name := range meta.emitted {
		lower := strings.ToLower(strings.TrimSpace(name))
		if _, ok := parsedSafe[lower]; ok {
			continue
		}
		if forPlay {
			if _, ok := parsedSensitive[lower]; ok {
				rep.ConfirmationHeaders = appendUniqueHeaderName(rep.ConfirmationHeaders, name)
				continue
			}
		}
		if IsDeepLinkHardForbiddenHeader(name) || (!forPlay && IsDeepLinkConfirmationHeader(name)) {
			rep.UnsupportedHeaders = appendUniqueHeaderName(rep.UnsupportedHeaders, name)
		} else {
			rep.OmittedHeaders = appendUniqueHeaderName(rep.OmittedHeaders, name)
		}
	}
}

// shareConfigHeaders extracts User-Agent and Referer (which travel as their
// own parameters) from a config header map and filters the rest.
func shareConfigHeaders(headers map[string]string, includeSecrets bool) (ua, referer, block string, meta shareHeaderExportMeta, err error) {
	if len(headers) == 0 {
		return "", "", "", meta, nil
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	rest := make(map[string]string, len(headers))
	for _, k := range keys {
		v := headers[k]
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "user-agent":
			ua = strings.TrimSpace(v)
		case "referer":
			referer = strings.TrimSpace(v)
		default:
			rest[k] = v
		}
	}
	if hasDeepLinkControls(ua) || hasDeepLinkControls(referer) {
		return "", "", "", meta, ErrDeepLinkShareInvalid
	}
	block, meta, err = formatShareHeaderMap(rest, includeSecrets, false)
	if err != nil {
		return "", "", "", meta, err
	}
	return ua, referer, block, meta, nil
}

var shareSemicolonValueHeaders = map[string]struct{}{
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

func splitShareHeaderKV(seg string) (string, string, byte, bool) {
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
	k := strings.Trim(seg[:idx], " \t")
	v := strings.Trim(seg[idx+1:], " \t")
	if k == "" || strings.ContainsAny(k, " \t") {
		return "", "", 0, false
	}
	return k, v, delim, true
}

func visitShareHeaderLine(line string, visit func(name, value string)) {
	line = strings.Trim(line, " \t")
	if line == "" {
		return
	}
	if name, value, delim, ok := splitShareHeaderKV(line); ok && delim == ':' {
		visit(name, value)
		return
	}
	var name, value string
	var continuation strings.Builder
	emit := func() {
		if continuation.Len() != 0 {
			value = continuation.String()
			continuation.Reset()
		}
		visit(name, value)
	}
	for line != "" {
		segment, rest, _ := strings.Cut(line, ";")
		line = strings.Trim(rest, " \t")
		segment = strings.Trim(segment, " \t")
		if segment == "" {
			continue
		}
		key, val, _, ok := splitShareHeaderKV(segment)
		if !ok && name != "" {
			if continuation.Len() == 0 {
				continuation.WriteString(value)
			}
			continuation.WriteString("; ")
			continuation.WriteString(segment)
			continue
		}
		if name != "" {
			emit()
		}
		if !ok {
			visit("", segment)
			continue
		}
		name, value = key, val
		if _, wholeLine := shareSemicolonValueHeaders[strings.ToLower(key)]; wholeLine {
			if line != "" {
				if value != "" {
					value += "; "
				}
				value += line
			}
			break
		}
	}
	if name != "" {
		emit()
	}
}

func hasDeepLinkControlsExceptNewlineAndTab(s string) bool {
	for _, r := range s {
		if r == '\n' || r == '\t' {
			continue
		}
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func parseShareHeaderBlockMap(raw string) (map[string]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	if hasDeepLinkControlsExceptNewlineAndTab(normalized) {
		return nil, ErrDeepLinkShareInvalid
	}
	parsed := make(map[string]string)
	keyByLower := make(map[string]string)
	var parseErr error
	for _, line := range strings.Split(normalized, "\n") {
		visitShareHeaderLine(line, func(name, value string) {
			if parseErr != nil {
				return
			}
			if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(value) || hasDeepLinkControls(value) {
				parseErr = ErrDeepLinkShareInvalid
				return
			}
			lower := strings.ToLower(name)
			if prev, exists := keyByLower[lower]; exists && prev != name {
				delete(parsed, prev)
			}
			keyByLower[lower] = name
			parsed[name] = value
		})
		if parseErr != nil {
			return nil, parseErr
		}
	}
	return parsed, nil
}

// ShareHeaderBlockHasSensitiveHeaders reports whether a channel's raw header
// block (accepting both ":" and "=" assignments) contains any shareable
// sensitive header that the opt-in secrets toggle can include.
func ShareHeaderBlockHasSensitiveHeaders(raw string) bool {
	parsed, err := parseShareHeaderBlockMap(raw)
	if err != nil {
		return false
	}
	for name := range parsed {
		if !IsDeepLinkHardForbiddenHeader(name) && IsSensitiveShareHeader(name) {
			return true
		}
	}
	return false
}

// shareHeaderBlock parses the channel's raw header block (accepting both
// "Key: Value" and "Key=Value" assignments consistent with playback) and
// applies the same credential filtering as config headers.
func shareHeaderBlock(raw string, includeSecrets, forPlay bool) (string, shareHeaderExportMeta, error) {
	var meta shareHeaderExportMeta
	parsed, err := parseShareHeaderBlockMap(raw)
	if err != nil || len(parsed) == 0 {
		return "", meta, err
	}
	return formatShareHeaderMap(parsed, includeSecrets, forPlay)
}

func formatShareHeaderMap(headers map[string]string, includeSecrets, forPlay bool) (string, shareHeaderExportMeta, error) {
	var meta shareHeaderExportMeta
	if len(headers) == 0 {
		return "", meta, nil
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	count := 0
	capped := false
	for _, k := range keys {
		v := headers[k]
		if !httpguts.ValidHeaderFieldName(k) || !httpguts.ValidHeaderFieldValue(v) || hasDeepLinkControls(v) {
			return "", meta, ErrDeepLinkShareInvalid
		}
		if IsDeepLinkHardForbiddenHeader(k) {
			meta.unsupported = appendUniqueHeaderName(meta.unsupported, k)
			if forPlay {
				// Never emit hard-forbidden headers (e.g. Proxy-Authorization, Host)
				// into play links where the receiver cannot apply them.
				continue
			}
			if !includeSecrets {
				continue
			}
		}
		if !includeSecrets && IsSensitiveShareHeader(k) {
			meta.omitted = appendUniqueHeaderName(meta.omitted, k)
			continue
		}
		if capped || count >= maxDeepLinkHeaders {
			capped = true
			meta.omitted = appendUniqueHeaderName(meta.omitted, k)
			continue
		}
		separator := 0
		if count > 0 {
			separator = 1
		}
		if b.Len()+separator+len(k)+2+len(v) > maxDeepLinkHeaderBytes {
			capped = true
			meta.omitted = appendUniqueHeaderName(meta.omitted, k)
			continue
		}
		if count > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(k)
		b.WriteString(": ")
		b.WriteString(v)
		meta.emitted = appendUniqueHeaderName(meta.emitted, k)
		count++
	}
	return b.String(), meta, nil
}

// IsSensitiveShareHeader reports whether a header name carries authentication
// or session credentials that the default (includeSecrets = false) share link
// export must never emit.
func IsSensitiveShareHeader(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "user-agent", "accept", "accept-encoding", "accept-language",
		"range", "if-range", "if-modified-since", "if-none-match",
		"cache-control", "pragma":
		return false
	default:
		return true
	}
}

func setShareHeaderFields(q url.Values, ua, referer, headers string, includeSecrets bool) {
	if ua != "" {
		q.Set("ua", ua)
	}
	if referer != "" {
		if includeSecrets {
			q.Set("referer", referer)
		} else if u, err := url.Parse(referer); err == nil {
			redactShareURL(u)
			q.Set("referer", u.String())
		}
	}
	if headers != "" {
		q.Set("headers", headers)
	}
}

func firstShareEPG(cfg *Config, includeSecrets bool) string {
	candidates := make([]string, 0, 1+len(cfg.URLTvgs))
	if strings.TrimSpace(cfg.EPGURL) != "" {
		candidates = append(candidates, cfg.EPGURL)
	}
	candidates = append(candidates, cfg.URLTvgs...)
	for _, raw := range candidates {
		if !includeSecrets && ShareURLHasEmbeddedSecrets(raw) {
			continue
		}
		u, err := shareEndpointURL(raw, false, includeSecrets)
		if err == nil && u != "" {
			return u
		}
	}
	return ""
}

func shareTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func hasDeepLinkControls(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// finalizeShareDeepLink rejects control bytes and self-validates the link
// through the same parser every other app uses. A config link must resolve to
// the intended config type; play links must resolve to the play action.
func finalizeShareDeepLink(out string, want ConfigType) (string, *ConfigDeepLink, error) {
	if hasDeepLinkControls(out) {
		return "", nil, ErrDeepLinkShareInvalid
	}
	dl, err := ParseDeepLink(out)
	if err != nil {
		return "", nil, ErrDeepLinkShareInvalid
	}
	if want != "" && dl.Type != want {
		return "", nil, ErrDeepLinkShareInvalid
	}
	if want == "" && dl.Action != "play" {
		return "", nil, ErrDeepLinkShareInvalid
	}
	return out, dl, nil
}

// LimitVODMetadata bounds descriptive provider text shared by ingestion and
// backup export, cutting only at a UTF-8 rune boundary.
func LimitVODMetadata(value string) string {
	const maxBytes = 8 << 10
	if len(value) <= maxBytes {
		return value
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end]
}

// IsBoundedVODMetadata reports the descriptive channel fields safe to truncate.
func IsBoundedVODMetadata(key string) bool {
	switch key {
	case KeyVODPlot, KeyVODRating, KeyVODAdded:
		return true
	default:
		return false
	}
}
