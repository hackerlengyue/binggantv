package model

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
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
	KeySourceProxyID     = "source-proxy-id"
	KeySourceDirectProxy = "source-direct-proxy"
	KeyMergeSourceID     = "merge-source-id"
	KeyXtreamServer      = "xtream-server"
	KeyXtreamUser        = "xtream-user"
	KeyXtreamPass        = "xtream-pass"
	KeySkipGlobalHeaders = "skip-global-headers"
)

// KeyForceBuiltinPlayer selects the built-in player for a channel.
const KeyForceBuiltinPlayer = "force-builtin-player"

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
func (p UserProxy) URLString() string {
	scheme := "http"
	if strings.EqualFold(strings.TrimSpace(p.Type), "SOCKS5") || strings.EqualFold(strings.TrimSpace(p.Type), "SOCKS5H") {
		scheme = "socks5"
	}
	host := strings.TrimSpace(p.Host)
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
// normalized to a single bracket pair, mirroring URLString.
func (p UserProxy) DisplayName() string {
	if n := strings.TrimSpace(p.Name); n != "" {
		return n
	}
	host := strings.Trim(strings.TrimSpace(p.Host), "[]")
	return strings.ToUpper(strings.TrimSpace(p.Type)) + " " + net.JoinHostPort(host, strings.TrimSpace(p.Port))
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
	Action    string // "add", "play", "xtream", "stalker", "remote", "blank"
	Type      ConfigType
	Title     string
	URL       string
	Username  string
	Password  string
	MAC       string
	EPGURL    string
	UserAgent string
	Referer   string
	Headers   string

	// Optional add-config prefill flags carried by the link (APTV Ch. 4.10).
	Proxy           string // HTTP/SOCKS5 proxy URL for this config
	AutoRefresh     bool   // refresh the source automatically when it is opened
	RefreshInterval int    // refresh interval in minutes (0 = leave the default)
	DisablePreview  bool   // never fetch preview images for this config
	DisableDelay    bool   // hide the delay badge for this config
}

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
// The scheme and action are case-insensitive (KANKAN://PLAY works). Percent-decoded
// parameter values have C0 control bytes and DEL stripped: deep links arrive from other
// apps and browsers, and their values are persisted as channel names, URLs, user agents,
// referers and headers, then re-exported into playlist files, so CR/LF/NUL smuggled via
// %0D/%0A/%00 must not survive past the parser. Values consisting only of control
// bytes or whitespace are treated as absent.
func ParseDeepLink(rawURL string) (*ConfigDeepLink, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("无效深链地址：%w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "aptv" && scheme != "kankan" {
		return nil, fmt.Errorf("不支持的深链协议：%s", u.Scheme)
	}
	q := u.Query()
	action := strings.ToLower(strings.TrimSpace(u.Host))
	if action == "" {
		action = strings.ToLower(strings.Trim(u.Path, "/"))
	}
	dl := &ConfigDeepLink{
		Action:          action,
		Title:           strings.TrimSpace(firstQuery(q, "title", "name")),
		URL:             strings.TrimSpace(firstQuery(q, "url", "remoteUrl", "server", "portal")),
		Username:        strings.TrimSpace(firstQuery(q, "username", "user")),
		Password:        strings.TrimSpace(firstQuery(q, "password", "pass")),
		MAC:             strings.TrimSpace(firstQuery(q, "mac")),
		EPGURL:          strings.TrimSpace(firstQuery(q, "epg", "epgUrl", "epg_url")),
		UserAgent:       strings.TrimSpace(firstQuery(q, "ua", "userAgent", "user-agent")),
		Referer:         strings.TrimSpace(firstQuery(q, "referer", "referrer")),
		Headers:         strings.TrimSpace(firstQueryMultiline(q, "headers", "header")),
		Proxy:           strings.TrimSpace(firstQuery(q, "proxy", "httpProxy", "http_proxy", "socks5", "socks5Proxy", "socks5_proxy")),
		AutoRefresh:     parseDeepLinkBool(firstQuery(q, "auto_refresh", "autoRefresh", "auto-refresh")),
		RefreshInterval: parseDeepLinkMinutes(firstQuery(q, "refresh_interval", "refreshInterval", "refresh-interval")),
		DisablePreview:  parseDeepLinkBool(firstQuery(q, "disable_preview", "disablePreview", "disable-preview", "no_preview", "noPreview")),
		DisableDelay:    parseDeepLinkBool(firstQuery(q, "disable_delay", "disableDelay", "disable-delay", "hide_delay", "hideDelay")),
	}
	typeParam := strings.ToLower(strings.TrimSpace(stripDeepLinkControls(q.Get("type"))))
	// play keeps precedence over every add-shape action, exactly as before; blank is the only
	// add shape that does not need a source URL.
	switch {
	case action == "play" || typeParam == "play":
		dl.Action = "play"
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
	return dl, nil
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

func firstQuery(q url.Values, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(stripDeepLinkControls(q.Get(k))); v != "" {
			return v
		}
	}
	return ""
}

func firstQueryMultiline(q url.Values, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(stripDeepLinkHeaderControls(q.Get(k))); v != "" {
			return v
		}
	}
	return ""
}

// stripDeepLinkHeaderControls normalizes CRLF/CR line breaks to LF so multi-line
// HTTP header blocks in deep links remain intact for ParseCustomHeaders, while
// stripping NUL, other C0 control bytes (except LF and HTAB), and DEL (0x7F).
func stripDeepLinkHeaderControls(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\r':
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
			}
			b.WriteByte('\n')
		case c == '\n' || c == '\t':
			b.WriteByte(c)
		case c >= 0x20 && c != 0x7f:
			b.WriteByte(c)
		}
	}
	return b.String()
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
